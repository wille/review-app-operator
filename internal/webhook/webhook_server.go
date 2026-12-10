package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/net/netutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	reviewapps "github.com/wille/review-app-operator/api/v1alpha1"
	"github.com/wille/review-app-operator/internal/metrics"
	"github.com/wille/review-app-operator/internal/utils"
)

var log = ctrl.Log.WithName("webhooks")

type WebhookBody struct {
	// ReviewAppConfigName is the name of the Review App to update
	ReviewAppConfigName string `json:"reviewAppName"`

	// ReviewAppConfigNamespace is the namespace of the Review App to update
	ReviewAppConfigNamespace string `json:"reviewAppNamespace"`

	// RepositoryURL is the repository url, eg https://github.com/wille/review-app-operator
	RepositoryURL string `json:"repositoryUrl"`

	// BranchName is the affected branch
	BranchName string `json:"branchName"`

	// PullRequestURL is the URL to the pull request
	PullRequestURL string `json:"pullRequestUrl"`

	PullRequestNumber int `json:"pullRequestNumber"`

	// Image is the image to deploy
	// Only used on POST hooks
	Image string `json:"image"`

	// Merged is if the PR is merged or closed
	// Only used on DELETE hooks
	Merged bool `json:"merged"`

	// Sender is the URL to the Github user who initiated the action
	Sender string `json:"sender"`

	// Method is the HTTP method the webhook is signed for, so that it can't be
	// replayed with another method
	Method string `json:"method"`

	// Timestamp is the unix time the webhook was signed at, so that it can't be
	// replayed later on
	Timestamp int64 `json:"timestamp"`
}

type WebhookServer struct {
	Addr string
	client.Client

	// PodReader lists pods directly from the API server to find why a rollout fails, so that
	// the webhook doesn't cache every pod in the namespaces
	PodReader client.Reader

	// PodLogs reads the logs of crashing containers
	PodLogs corev1client.PodsGetter

	// WebhookSecret signs the deploys of the action. Deploys can't authenticate with it if it is empty
	WebhookSecret string

	// IDTokens verifies the GitHub Actions ID tokens that deploys can authenticate with instead
	// of the webhook secret, for the repositories that ReviewAppConfigs allow. Deploys can't
	// authenticate with ID tokens if it is nil
	IDTokens *IDTokenVerifier

	// Serving reports whether the webhook accepts requests, for its readiness probe
	Serving *utils.Serving

	// ShutdownTimeout is how long the webhook waits for the requests in flight when it stops,
	// like deploys that stream their progress
	ShutdownTimeout time.Duration
}

func (wh WebhookServer) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", wh.Addr)
	if err != nil {
		return err
	}

	// Count from 0, so that the first refusals for a reason are an increase too
	for _, reason := range metrics.RefusedReasons {
		metrics.Refused.WithLabelValues(reason)
	}

	err = utils.Serve(ctx, netutil.LimitListener(ln, maxConnections), wh.httpServer(), wh.Serving, wh.ShutdownTimeout)
	log.Info("Stopped webhook server")
	return err
}

// httpServer returns the server of the webhook, with limits for clients that aren't authenticated
func (wh WebhookServer) httpServer() *http.Server {
	handler := http.NewServeMux()
	handler.Handle("/v1", wh)
	handler.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		http.NotFound(w, r)
	})

	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		// Doesn't limit how long deploys stream their progress, after the request is read
		ReadTimeout:    readTimeout,
		IdleTimeout:    idleTimeout,
		MaxHeaderBytes: maxHeaderBytes,
	}
}

// The limits keep clients that aren't authenticated from using up the memory of the webhook, which
// would end the deploys that it streams the progress of
const (
	// maxConnections is how many connections the webhook serves at once, with one for every deploy
	// that is in progress
	maxConnections = 250

	// maxWebhookBodyBytes is the maximum size of a request body
	maxWebhookBodyBytes = 16 << 10 // 16 KiB

	// maxHeaderBytes is the maximum size of the request headers, with the ID token
	maxHeaderBytes = 16 << 10 // 16 KiB

	// readHeaderTimeout limits how long clients may take to send the request headers
	readHeaderTimeout = 5 * time.Second

	// readTimeout limits how long clients may take to send the request
	readTimeout = 10 * time.Second

	// idleTimeout is longer than proxies keep idle connections, as they otherwise fail requests that
	// they send on a connection while it is closed
	idleTimeout = 15 * time.Minute
)

// lookupTimeout limits how long the webhook waits for the ReviewAppConfigs of a namespace that it
// can't read, like without permission to
var lookupTimeout = 5 * time.Second

// maxWebhookAge is how long after it was signed a webhook is accepted, allowing for clock skew
const maxWebhookAge = 5 * time.Minute

// validateReplay ensures that a signed webhook is only accepted for the method
// it was signed for, and only shortly after it was signed
func validateReplay(webhook WebhookBody, method string, now time.Time) error {
	if webhook.Method == "" || webhook.Timestamp == 0 {
		return errors.New("the webhook is not signed with a method and timestamp, update the review app action")
	}

	if webhook.Method != method {
		return fmt.Errorf("the webhook is signed for %s", webhook.Method)
	}

	if age := now.Sub(time.Unix(webhook.Timestamp, 0)); age > maxWebhookAge || age < -maxWebhookAge {
		return fmt.Errorf("the webhook was not signed within %s of the server time", maxWebhookAge)
	}

	return nil
}

// deployRequest is a request that may deploy or delete a review app
type deployRequest struct {
	webhook   WebhookBody
	reviewApp *reviewapps.ReviewAppConfig

	// number is the pull request whose review app the request may deploy and delete, or 0 for any.
	// The webhook secret allows every review app, and an ID token only the review app of its pull
	// request, as it doesn't prove that the branch is in the repository: pull requests from forks
	// have the branch names of the fork
	number int
}

// authenticate returns the claims of the GitHub Actions ID token that a request is authorized with, or
// nil for a request that is signed with the webhook secret, and the body of the request
func (wh WebhookServer) authenticate(w http.ResponseWriter, r *http.Request) (*githubClaims, []byte, error) {
	if rawToken, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		if wh.IDTokens == nil {
			return nil, nil, unauthorized(metrics.RefusedIDToken,
				errors.New("deploys can't authenticate with ID tokens, as the webhook has no ID token issuer"))
		}

		claims, err := wh.IDTokens.verify(r.Context(), rawToken)
		if err != nil {
			return nil, nil, unauthorized(metrics.RefusedIDToken, fmt.Errorf("invalid ID token: %w", err))
		}

		body, err := readBody(w, r)
		if err != nil {
			return &claims, nil, forbidden(metrics.RefusedBody, err)
		}
		return &claims, body, nil
	}

	if wh.WebhookSecret == "" {
		return nil, nil, unauthorized(metrics.RefusedUnauthenticated,
			errors.New("deploys can't authenticate with the webhook secret, only with GitHub Actions ID tokens"))
	}
	if r.Header.Get(signatureHeader) == "" {
		return nil, nil, unauthorized(metrics.RefusedUnauthenticated, errors.New("neither an ID token nor a signature"))
	}

	body, err := readBody(w, r)
	if err != nil {
		return nil, nil, unauthorized(metrics.RefusedBody, err)
	}
	if err := wh.validateWebhook(body, r); err != nil {
		return nil, nil, unauthorized(metrics.RefusedSignature, err)
	}
	return nil, body, nil
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("error reading body: %w", err)
	}
	return body, nil
}

// authorize returns what a request may deploy or delete, or the refusal of a request that may not.
// It adds who the request is from to log
func (wh WebhookServer) authorize(w http.ResponseWriter, r *http.Request, log *logr.Logger) (*deployRequest, error) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "POST, DELETE")
		return nil, explained(http.StatusMethodNotAllowed, metrics.RefusedMethod, errors.New("method not allowed"))
	}

	claims, body, err := wh.authenticate(w, r)
	if claims != nil {
		*log = log.WithValues(claims.logValues()...)
	}
	if err != nil {
		return nil, err
	}

	// Anyone can get an ID token for a repository of their own. Until the repository is one that may
	// deploy, requests are refused alike, so that they don't tell which ReviewAppConfigs exist
	deny := explained
	if claims != nil {
		deny = func(_ int, reason string, err error) *refusal { return forbidden(reason, err) }
	}

	var webhook WebhookBody
	if err := json.Unmarshal(body, &webhook); err != nil {
		return nil, deny(http.StatusBadRequest, metrics.RefusedBody, fmt.Errorf("error unmarshalling body: %w", err))
	}

	lookupCtx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()

	reviewApp := &reviewapps.ReviewAppConfig{}
	if err := wh.Get(lookupCtx, types.NamespacedName{
		Name:      webhook.ReviewAppConfigName,
		Namespace: webhook.ReviewAppConfigNamespace,
	}, reviewApp); err != nil {
		if lookupCtx.Err() != nil {
			return nil, fmt.Errorf("getting the ReviewAppConfig in time: %w", err)
		}

		// Refuse to create a PullRequest without a ReviewAppConfig, also when the operator doesn't
		// watch its namespace
		return nil, deny(http.StatusNotFound, metrics.RefusedReviewApp, fmt.Errorf("review app not found: %w", err))
	}

	// The webhook secret allows every review app
	number := 0

	// An ID token only allows deploys of the pull requests of the repositories of the ReviewAppConfig
	if claims != nil {
		number, err = authorizeIDToken(reviewApp, *claims, webhook, r.Method)
		if err != nil {
			countDeploy(r.Method, reviewApp, metrics.DeployRejected)

			if errors.Is(err, errRepositoryNotAllowed) {
				return nil, forbidden(metrics.RefusedRepository, err)
			}
			return nil, explained(http.StatusForbidden, metrics.RefusedPullRequest, err)
		}
	}

	if err := validateReplay(webhook, r.Method, time.Now()); err != nil {
		return nil, explained(http.StatusUnauthorized, metrics.RefusedReplay, err)
	}

	return &deployRequest{webhook: webhook, reviewApp: reviewApp, number: number}, nil
}

// countDeploy counts a deploy by its result. They are only counted for ReviewAppConfigs that exist, so
// that requests can't add labels
func countDeploy(method string, reviewApp *reviewapps.ReviewAppConfig, result string) {
	if method == http.MethodPost {
		metrics.Deploys.WithLabelValues(reviewApp.Name, result).Inc()
	}
}

// signatureHeader has the signature of a request that is signed with the webhook secret
const signatureHeader = "X-Hub-Signature-256"

func (wh WebhookServer) validateWebhook(body []byte, r *http.Request) error {
	signature := r.Header.Get(signatureHeader)

	_hmac := hmac.New(sha256.New, []byte(wh.WebhookSecret))

	if _, err := _hmac.Write(body); err != nil {
		return err
	}

	expectedSignature := "sha256=" + hex.EncodeToString(_hmac.Sum(nil))

	if !hmac.Equal([]byte(signature), []byte(expectedSignature)) {
		return errors.New("invalid signature")
	}

	return nil
}

func (wh WebhookServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Accept", "application/json")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	requestID := newRequestID()
	log := requestLogger(r, requestID)

	request, err := wh.authorize(w, r, &log)
	if err != nil {
		refuse(w, log, requestID, err)
		return
	}
	webhook, reviewApp, number := request.webhook, request.reviewApp, request.number

	deployed := func(result string) {
		countDeploy(r.Method, reviewApp, result)
	}

	pullRequestResourceName := utils.GetResourceName(reviewApp.Name, webhook.BranchName)

	// TODO unify with pullrequest.go
	name := types.NamespacedName{
		Name:      pullRequestResourceName,
		Namespace: reviewApp.Namespace,
	}

	switch r.Method {
	case http.MethodDelete:
		log.Info("Delete webhook received", "name", name)

		if err := deletePullRequestByName(wh.Client, name, webhook.BranchName, number); err != nil {
			if apierrors.IsNotFound(err) || errors.Is(err, errNameConflict) || errors.Is(err, errOtherPullRequest) {
				// Closing a pull request without a review app, like when its first deploy
				// failed, it was already deleted or the branch has the review app of another
				// pull request, leaves nothing to do
				log.Info("No review app to delete", "name", name, "reason", err.Error())
				http.Error(w, fmt.Sprintf("No review app to delete for branch \"%s\"", webhook.BranchName), http.StatusOK)
				return
			}

			log.Error(err, "Error deleting pull request", "name", name)
			http.Error(w, "Error deleting pull request", http.StatusInternalServerError)
			return
		}

		log.Info("Pull request deleted", "name", name)
		http.Error(w, "Pull request deleted", http.StatusOK)
		return
	case http.MethodPost:
		log.Info("Create webhook received", "webhook", webhook)
		start := time.Now()

		// The ReviewAppConfig must define at least one deployment with at least
		// one host template before we can deploy and report back a URL.
		if len(reviewApp.Spec.Deployments) == 0 || len(reviewApp.Spec.Deployments[0].HostTemplates) == 0 {
			err := errors.New("ReviewAppConfig has no deployments or host templates configured")
			log.Error(err, "Invalid ReviewAppConfig", "name", reviewApp.Name)
			deployed(metrics.DeployFailed)
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}

		pr, err := createOrUpdatePullRequest(
			r.Context(),
			wh.Client,
			podInspector{reader: wh.PodReader, logs: wh.PodLogs},
			reviewApp,
			webhook,
			number,
			w,
		)
		if err != nil && errors.Is(r.Context().Err(), context.Canceled) {
			// The client left, like a CI run that is canceled by the next push. The controller
			// still deploys the review app
			log.Info("Deploy canceled", "name", name)
			deployed(metrics.DeployCanceled)
			return
		}
		if err != nil {
			// The status code can't be changed once the deployment progress has started
			// streaming, so clients must check that the response ends with the review app URL
			log.Error(err, "Error deploying", "name", name)
			if errors.Is(err, errOtherPullRequest) {
				deployed(metrics.DeployRejected)
			} else {
				deployed(metrics.DeployFailed)
			}
			http.Error(w, "Error deploying: "+err.Error(), http.StatusInternalServerError)
			return
		}

		urls, err := utils.GetURLs(*reviewApp, *pr)
		if err != nil {
			log.Error(err, "Error creating deployment url from template")
			deployed(metrics.DeployFailed)
			http.Error(w, "Error creating deployment url from template", http.StatusInternalServerError)
			return
		}

		deployed(metrics.DeploySucceeded)
		metrics.DeployDuration.WithLabelValues(reviewApp.Name).Observe(time.Since(start).Seconds())

		// The URL of the review app is the first URL of the first deployment, which GitHub links
		// the deployment of the pull request to
		deploymentUrl := urls[0].URLs[0]
		log.Info("Successfully deployed", "url", deploymentUrl)

		// Since the response is streamed to the Github Action so you can follow progress in real
		// time, the action parses the URLs from the text. It lists every URL of every deployment
		// on the pull request, and older actions only read the URL of the review app on the last line
		for _, deployment := range urls {
			for _, url := range deployment.URLs {
				writeFlush(w, fmt.Sprintf("URL of %s: %s\n", deployment.Deployment, url))
			}
		}
		_, _ = w.Write([]byte("Review App URL: " + deploymentUrl))
		return
	}
}
