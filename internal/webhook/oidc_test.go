package webhook

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2" //nolint:staticcheck // dot-import is idiomatic for Ginkgo specs
	. "github.com/onsi/gomega"    //nolint:staticcheck // dot-import is idiomatic for Gomega matchers
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	reviewapps "github.com/wille/review-app-operator/api/v1alpha1"
	"github.com/wille/review-app-operator/internal/metrics"
)

// fakeIssuer issues ID tokens like GitHub Actions, and serves the keys to verify them with
type fakeIssuer struct {
	URL string
	key *rsa.PrivateKey

	// keyRequests counts the requests for the keys, which fail while failing is set
	keyRequests atomic.Int32
	failing     atomic.Bool
}

// newFakeIssuer starts an issuer that is stopped after the spec
func newFakeIssuer() *fakeIssuer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())

	issuer := &fakeIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                issuer.URL,
			"jwks_uri":                              issuer.URL + "/.well-known/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/.well-known/jwks", func(w http.ResponseWriter, r *http.Request) {
		issuer.keyRequests.Add(1)
		if issuer.failing.Load() {
			http.Error(w, "Too many requests", http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &issuer.key.PublicKey, KeyID: "key", Algorithm: string(jose.RS256), Use: "sig"},
		}})
	})

	server := httptest.NewServer(mux)
	DeferCleanup(server.Close)
	issuer.URL = server.URL

	return issuer
}

// sign returns an ID token for a pull request workflow, with claims that change the defaults
func (i *fakeIssuer) sign(claims map[string]any) string {
	return signToken(i.key, i.idTokenClaims(claims))
}

// idTokenClaims are the claims of an ID token of the pull request workflow of octo-org/app
// for pull request 42 of the feature branch, changed by claims
func (i *fakeIssuer) idTokenClaims(claims map[string]any) map[string]any {
	now := time.Now()
	defaults := map[string]any{
		"iss":        i.URL,
		"aud":        "review-app-operator",
		"sub":        "repo:octo-org/app:pull_request",
		"iat":        now.Unix(),
		"nbf":        now.Unix(),
		"exp":        now.Add(5 * time.Minute).Unix(),
		"repository": "octo-org/app",
		"event_name": "pull_request",
		"head_ref":   "feature",
		"base_ref":   "main",
		"ref":        "refs/pull/42/merge",
	}
	maps.Copy(defaults, claims)
	return defaults
}

// signToken signs claims with key into a JWT
func signToken(key *rsa.PrivateKey, claims map[string]any) string {
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "key", Algorithm: string(jose.RS256)}},
		(&jose.SignerOptions{}).WithType("JWT"),
	)
	Expect(err).NotTo(HaveOccurred())

	payload, err := json.Marshal(claims)
	Expect(err).NotTo(HaveOccurred())

	signed, err := signer.Sign(payload)
	Expect(err).NotTo(HaveOccurred())

	token, err := signed.CompactSerialize()
	Expect(err).NotTo(HaveOccurred())
	return token
}

var _ = Describe("Deploy webhook with GitHub Actions ID tokens", func() {
	var (
		c      client.Client
		issuer *fakeIssuer
		server WebhookServer
		logs   *capturedLogs

		// elapsed is how much time has passed for the keys of the issuer
		elapsed time.Duration
	)

	BeforeEach(func() {
		scheme := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
		Expect(reviewapps.AddToScheme(scheme)).To(Succeed())

		reviewApp := &reviewapps.ReviewAppConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
			Spec: reviewapps.ReviewAppConfigSpec{
				Repositories: []string{"octo-org/other", "Octo-Org/App"},
				Deployments: []reviewapps.Deployments{{
					Name:                "web",
					TargetContainerName: "web",
					TargetContainerPort: 80,
					HostTemplates:       []string{"{{.BranchName}}.example.com"},
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "nginx:1"}}},
					},
				}},
			},
		}

		// A ReviewAppConfig of another repository
		otherApp := reviewApp.DeepCopy()
		otherApp.Name = "other-app"
		otherApp.Spec.Repositories = []string{"octo-org/other-app"}

		// The deployment of the review app, rolled out with the deployed image
		isController := true
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "app-web-feature",
				Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: reviewapps.GroupVersion.String(),
					Kind:       "PullRequest",
					Name:       "app-feature",
					UID:        "app-feature",
					Controller: &isController,
				}},
			},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "nginx:2"}}},
			}},
		}

		c = fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(reviewApp, otherApp, deployment).
			WithStatusSubresource(&reviewapps.PullRequest{}).
			// Like the cache of the operator
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					switch key.Namespace {
					case "unwatched":
						return fmt.Errorf("unable to get: %v because of unknown namespace for the cache", key)
					case "unreadable":
						<-ctx.Done()
						return ctx.Err()
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).
			Build()

		logs = captureLogs()
		elapsed = 0
		issuer = newFakeIssuer()
		server = WebhookServer{
			Client:        c,
			PodReader:     c,
			WebhookSecret: "secret",
			IDTokens: &IDTokenVerifier{
				Issuer:    issuer.URL,
				Audience:  "review-app-operator",
				transport: &issuerTransport{base: http.DefaultTransport, now: func() time.Time { return time.Now().Add(elapsed) }},
			},
		}
	})

	// webhookBody is the body of a webhook for a pull request of the feature branch
	webhookBody := func(method, name, namespace string, number int) []byte {
		body, err := json.Marshal(map[string]any{
			"reviewAppName":      name,
			"reviewAppNamespace": namespace,
			"branchName":         "feature",
			"pullRequestNumber":  number,
			"image":              "nginx:2",
			"method":             method,
			"timestamp":          time.Now().Unix(),
		})
		Expect(err).NotTo(HaveOccurred())
		return body
	}

	// send sends a request with the ID token, from a client behind a proxy
	send := func(method, token string, body io.Reader) *httptest.ResponseRecorder {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		req := httptest.NewRequestWithContext(ctx, method, "/v1", body)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.7")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)

		return rec
	}

	// serveFor sends a webhook for a pull request of the feature branch with the ID token
	serveFor := func(method, token string, number int) *httptest.ResponseRecorder {
		return send(method, token, bytes.NewReader(webhookBody(method, "app", "default", number)))
	}

	// serve sends a webhook for pull request 42 of the feature branch with the ID token
	serve := func(method, token string) *httptest.ResponseRecorder {
		return serveFor(method, token, 42)
	}

	// pullRequest returns the review app of the feature branch
	pullRequest := func() *reviewapps.PullRequest {
		var pr reviewapps.PullRequest
		Expect(c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "app-feature"}, &pr)).To(Succeed())
		return &pr
	}

	It("deploys the pull request of a repository that the ReviewAppConfig allows", func() {
		succeeded := metrics.Deploys.WithLabelValues("app", metrics.DeploySucceeded)
		duration := metrics.DeployDuration.WithLabelValues("app")
		succeededBefore, durationBefore := testutil.ToFloat64(succeeded), histogramCount(duration)

		rec := serve(http.MethodPost, issuer.sign(nil))

		Expect(rec.Code).To(Equal(http.StatusCreated), rec.Body.String())
		Expect(rec.Body.String()).To(HaveSuffix("Review App URL: https://feature.example.com"))
		Expect(testutil.ToFloat64(succeeded) - succeededBefore).To(BeEquivalentTo(1))
		Expect(histogramCount(duration) - durationBefore).To(BeEquivalentTo(1))
	})

	It("deletes the review app of the pull request", func() {
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusCreated))

		rec := serve(http.MethodDelete, issuer.sign(nil))

		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(Equal("Pull request deleted\n"))
	})

	// The ID token of a merged pull request is for the branch it was merged into
	It("deletes the review app of a merged pull request", func() {
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusCreated))

		rec := serve(http.MethodDelete, issuer.sign(map[string]any{"ref": "refs/heads/main"}))

		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		Expect(rec.Body.String()).To(Equal("Pull request deleted\n"))
	})

	DescribeTable("refuses to delete with ID tokens that don't allow it",
		func(claims map[string]any, message string) {
			Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusCreated))

			rec := serve(http.MethodDelete, issuer.sign(claims))

			Expect(rec.Code).To(Equal(http.StatusForbidden))
			Expect(rec.Body.String()).To(ContainSubstring(message))
			Expect(pullRequest().Status.PullRequestNumber).To(Equal(42))
		},
		Entry("from a branch that the pull request isn't merged into", map[string]any{"ref": "refs/heads/release"},
			"the ID token is from refs/heads/release, not pull request 42"),
		Entry("from a branch without a pull request", map[string]any{"ref": "refs/heads/main", "base_ref": ""},
			"the ID token is from refs/heads/main, not pull request 42"),
		Entry("from a merged pull request of another branch", map[string]any{"ref": "refs/heads/main", "head_ref": "other"},
			`the ID token is from the branch "other", not "feature"`),
	)

	// Anyone can get an ID token for a repository of their own, so the response must not tell
	// which ReviewAppConfigs exist
	DescribeTable("refuses repositories alike, whichever review app they name",
		func(repository, name, namespace, reason, logged string) {
			refused := metrics.Refused.WithLabelValues(reason)
			refusedBefore := testutil.ToFloat64(refused)

			for _, method := range []string{http.MethodPost, http.MethodDelete} {
				rec := send(method, issuer.sign(map[string]any{"repository": repository}),
					bytes.NewReader(webhookBody(method, name, namespace, 42)))

				Expect(rec.Code).To(Equal(http.StatusForbidden))
				Expect(rec.Body.String()).To(MatchRegexp(forbiddenResponse))
			}

			Expect(testutil.ToFloat64(refused) - refusedBefore).To(BeEquivalentTo(2))
			Expect(logs.last("Refused request")).To(HaveKeyWithValue("error", logged))
		},
		Entry("that exists", "octo-org/attacker", "app", "default", metrics.RefusedRepository,
			"repository not allowed: the ReviewAppConfig app does not allow deploys from octo-org/attacker, which can be added to its spec.repositories"),
		Entry("that doesn't exist", "octo-org/attacker", "guess", "default", metrics.RefusedReviewApp,
			`review app not found: reviewappconfigs.reviewapps.william.nu "guess" not found`),
		Entry("in another namespace", "octo-org/attacker", "app", "guess", metrics.RefusedReviewApp,
			`review app not found: reviewappconfigs.reviewapps.william.nu "app" not found`),
		Entry("in a namespace that the operator doesn't watch", "octo-org/attacker", "app", "unwatched", metrics.RefusedReviewApp,
			"review app not found: unable to get: unwatched/app because of unknown namespace for the cache"),
		Entry("of another repository", "octo-org/app", "other-app", "default", metrics.RefusedRepository,
			"repository not allowed: the ReviewAppConfig other-app does not allow deploys from octo-org/app, which can be added to its spec.repositories"),
		Entry("that doesn't exist, for a repository that may deploy", "octo-org/app", "guess", "default", metrics.RefusedReviewApp,
			`review app not found: reviewappconfigs.reviewapps.william.nu "guess" not found`),
	)

	DescribeTable("refuses repositories alike, whatever else they send",
		func(body string) {
			rec := send(http.MethodPost, issuer.sign(map[string]any{"repository": "octo-org/attacker"}), strings.NewReader(body))

			Expect(rec.Code).To(Equal(http.StatusForbidden))
			Expect(rec.Body.String()).To(MatchRegexp(forbiddenResponse))
			Expect(logs.last("Refused request")).To(HaveKeyWithValue("reason", metrics.RefusedBody))
		},
		Entry("nothing", ""),
		Entry("something that isn't a webhook", "}{"),
		Entry("something too large", strings.Repeat(" ", maxWebhookBodyBytes+1)),
	)

	// The cache of a namespace never syncs without permission to read it
	It("doesn't wait for a namespace that can't be read", func() {
		timeout := lookupTimeout
		lookupTimeout = 100 * time.Millisecond
		DeferCleanup(func() { lookupTimeout = timeout })

		start := time.Now()
		rec := send(http.MethodPost, issuer.sign(nil), bytes.NewReader(webhookBody(http.MethodPost, "app", "unreadable", 42)))

		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second))

		By("deploying to the others")
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusCreated))
	})

	It("logs where refused requests are from", func() {
		token := issuer.sign(map[string]any{"repository": "octo-org/attacker", "actor": "mallory", "run_id": "1234"})

		rec := serve(http.MethodPost, token)

		line := logs.last("Refused request")
		Expect(line).To(HaveKeyWithValue("clientIP", "203.0.113.7"))
		Expect(line).To(HaveKeyWithValue("forwardedFor", "198.51.100.1, 203.0.113.7"))
		Expect(line).To(HaveKeyWithValue("remoteAddr", "192.0.2.1:1234"))
		Expect(line).To(HaveKeyWithValue("repository", "octo-org/attacker"))
		Expect(line).To(HaveKeyWithValue("actor", "mallory"))
		Expect(line).To(HaveKeyWithValue("run", "1234"))
		Expect(line).To(HaveKeyWithValue("reason", metrics.RefusedRepository))
		Expect(rec.Body.String()).To(HaveSuffix("for request %s\n", line["request"]))
		Expect(logs.String()).NotTo(ContainSubstring(token))
	})

	DescribeTable("logs the IP of the client",
		func(forwardedFor []string, ip string) {
			req := httptest.NewRequest(http.MethodPost, "/v1", nil)
			req.Header["X-Forwarded-For"] = forwardedFor
			server.ServeHTTP(httptest.NewRecorder(), req)

			Expect(logs.last("Refused request")).To(HaveKeyWithValue("clientIP", ip))
		},
		Entry("without a proxy", nil, "192.0.2.1"),
		Entry("from the proxy", []string{"203.0.113.7"}, "203.0.113.7"),
		Entry("from the proxy, not from the client", []string{"198.51.100.1, 203.0.113.7"}, "203.0.113.7"),
		Entry("from the last header", []string{"198.51.100.1", "203.0.113.7"}, "203.0.113.7"),
		Entry("with IPv6", []string{"2001:db8::1"}, "2001:db8::1"),
		Entry("that isn't one", []string{"not an IP"}, "192.0.2.1"),
		Entry("with any text as a zone", []string{"fe80::1%" + strings.Repeat("a", 10_000)}, "192.0.2.1"),
	)

	It("logs which workflow deployed", func() {
		Expect(serve(http.MethodPost, issuer.sign(map[string]any{"actor": "octocat"})).Code).To(Equal(http.StatusCreated))

		Expect(logs.last("Create webhook received")).To(And(
			HaveKeyWithValue("repository", "octo-org/app"),
			HaveKeyWithValue("actor", "octocat"),
			HaveKeyWithValue("clientIP", "203.0.113.7"),
		))
	})

	DescribeTable("refuses ID tokens that don't allow the deploy",
		func(claims map[string]any, message string) {
			rec := serve(http.MethodPost, issuer.sign(claims))

			Expect(rec.Code).To(Equal(http.StatusForbidden))
			Expect(rec.Body.String()).To(ContainSubstring(message))
		},
		Entry("from a workflow that isn't for a pull request", map[string]any{"event_name": "push"},
			"the ID token is from a push workflow"),
		Entry("from another branch", map[string]any{"head_ref": "main"},
			`the ID token is from the branch "main", not "feature"`),
		Entry("from another pull request", map[string]any{"ref": "refs/pull/41/merge"},
			"the ID token is from refs/pull/41/merge, not pull request 42"),
		Entry("from a merged pull request", map[string]any{"ref": "refs/heads/main"},
			`the ID token is from the merged pull request of the branch "feature", which can only delete its review app`),
	)

	// The ID token of a pull request from a fork is for the repository of the ReviewAppConfig, with
	// the branch name of the fork, which can be the branch name of another pull request
	Describe("from a fork with the branch name of another pull request", func() {
		forkToken := func() string {
			return issuer.sign(map[string]any{"ref": "refs/pull/43/merge"})
		}

		BeforeEach(func() {
			Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusCreated))
		})

		It("doesn't replace the review app of the other pull request", func() {
			rejected := metrics.Deploys.WithLabelValues("app", metrics.DeployRejected)
			rejectedBefore := testutil.ToFloat64(rejected)

			rec := serveFor(http.MethodPost, forkToken(), 43)

			Expect(rec.Code).To(Equal(http.StatusConflict))
			Expect(rec.Body.String()).To(ContainSubstring(`branch "feature" has the review app of pull request 42, not 43`))
			Expect(testutil.ToFloat64(rejected) - rejectedBefore).To(BeEquivalentTo(1))
			Expect(pullRequest().Status.PullRequestNumber).To(Equal(42))
		})

		It("doesn't delete the review app of the other pull request", func() {
			rec := serveFor(http.MethodDelete, forkToken(), 43)

			Expect(rec.Code).To(Equal(http.StatusOK))
			Expect(rec.Body.String()).To(ContainSubstring(`No review app to delete for branch "feature"`))
			Expect(pullRequest().Status.PullRequestNumber).To(Equal(42))
		})
	})

	It("deploys a review app that was last deployed without its pull request number", func() {
		Expect(c.Create(context.Background(), &reviewapps.PullRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "app-feature", Namespace: "default"},
			Spec:       reviewapps.PullRequestSpec{ReviewAppConfigRef: "app", BranchName: "feature", ImageName: "nginx:1"},
		})).To(Succeed())

		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusAccepted))

		// It is the review app of the pull request from then on
		Expect(pullRequest().Status.PullRequestNumber).To(Equal(42))
		Expect(serveFor(http.MethodPost, issuer.sign(map[string]any{"ref": "refs/pull/43/merge"}), 43).Code).
			To(Equal(http.StatusConflict))
	})

	It("creates no review app for a forbidden ID token", func() {
		rejected := metrics.Deploys.WithLabelValues("app", metrics.DeployRejected)
		rejectedBefore := testutil.ToFloat64(rejected)

		Expect(serve(http.MethodPost, issuer.sign(map[string]any{"repository": "octo-org/attacker"})).Code).To(Equal(http.StatusForbidden))
		Expect(testutil.ToFloat64(rejected) - rejectedBefore).To(BeEquivalentTo(1))

		var prs reviewapps.PullRequestList
		Expect(c.List(context.Background(), &prs)).To(Succeed())
		Expect(prs.Items).To(BeEmpty())
	})

	DescribeTable("rejects invalid ID tokens",
		func(token func() string, message string) {
			refused := metrics.Refused.WithLabelValues(metrics.RefusedIDToken)
			refusedBefore := testutil.ToFloat64(refused)

			rec := serve(http.MethodPost, token())

			Expect(rec.Code).To(Equal(http.StatusUnauthorized))
			Expect(rec.Body.String()).To(MatchRegexp(unauthorizedResponse))
			Expect(logs.last("Refused request")).To(HaveKeyWithValue("error", ContainSubstring(message)))
			Expect(testutil.ToFloat64(refused) - refusedBefore).To(BeEquivalentTo(1))
		},
		Entry("for another audience", func() string {
			return issuer.sign(map[string]any{"aud": "another-app"})
		}, `expected audience "review-app-operator" got ["another-app"]`),
		Entry("that expired", func() string {
			return issuer.sign(map[string]any{"exp": time.Now().Add(-time.Minute).Unix()})
		}, "token is expired"),
		Entry("from another issuer", func() string {
			return issuer.sign(map[string]any{"iss": "https://token.actions.example.com"})
		}, "invalid ID token"),
		Entry("signed with another key", func() string {
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			Expect(err).NotTo(HaveOccurred())
			return signToken(key, issuer.idTokenClaims(nil))
		}, "invalid ID token"),
		Entry("that aren't signed", func() string {
			return unsignedToken("none", issuer.idTokenClaims(nil))
		}, "invalid ID token"),
		Entry("signed with the public key as a secret", func() string {
			return unsignedToken("HS256", issuer.idTokenClaims(nil))
		}, "invalid ID token"),
		Entry("that aren't tokens", func() string { return "not-a-token" }, "invalid ID token"),
	)

	It("limits what invalid ID tokens write to the logs", func() {
		serve(http.MethodPost, issuer.sign(map[string]any{"aud": strings.Repeat("a", 10_000)}))

		Expect(len(logs.String())).To(BeNumerically("<", 2_000))
	})

	It("doesn't fetch the keys of the issuer for every forged ID token", func() {
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusCreated))

		key, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		for range 20 {
			Expect(serve(http.MethodPost, signToken(key, issuer.idTokenClaims(nil))).Code).To(Equal(http.StatusUnauthorized))
		}

		Expect(issuer.keyRequests.Load()).To(BeEquivalentTo(1))
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusAccepted))
	})

	It("doesn't fetch the keys of an issuer that fails for every ID token", func() {
		issuer.failing.Store(true)

		for range 20 {
			Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusUnauthorized))
		}

		Expect(issuer.keyRequests.Load()).To(BeEquivalentTo(1))

		By("fetching them once the issuer can have recovered")
		issuer.failing.Store(false)
		elapsed = 9 * time.Second
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusUnauthorized))
		elapsed = 11 * time.Second
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusCreated))
	})

	It("fetches the new keys of the issuer", func() {
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusCreated))

		key, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		issuer.key = key

		elapsed = 59 * time.Second
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusUnauthorized))
		elapsed = 61 * time.Second
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusAccepted))
	})

	Describe("over a connection", func() {
		var address string

		const readTimeout = time.Second

		BeforeEach(func() {
			httpServer := httptest.NewUnstartedServer(nil)
			httpServer.Config = server.httpServer()
			Expect(httpServer.Config.ReadTimeout).NotTo(BeZero())
			httpServer.Config.ReadTimeout = readTimeout
			httpServer.Start()
			DeferCleanup(httpServer.Close)
			address = httpServer.Listener.Addr().String()
		})

		It("refuses headers that are too large", func() {
			req, err := http.NewRequest(http.MethodPost, "http://"+address+"/v1", nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 2*maxHeaderBytes))
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()

			Expect(resp.StatusCode).To(Equal(http.StatusRequestHeaderFieldsTooLarge))
		})

		It("doesn't cut off deploys that take longer than requests may take to send", func() {
			var deployment appsv1.Deployment
			key := client.ObjectKey{Namespace: "default", Name: "app-web-feature"}
			Expect(c.Get(context.Background(), key, &deployment)).To(Succeed())
			image := deployment.Spec.Template.Spec.Containers[0].Image
			deployment.Spec.Template.Spec.Containers[0].Image = "nginx:1"
			Expect(c.Update(context.Background(), &deployment)).To(Succeed())

			go func() {
				defer GinkgoRecover()
				time.Sleep(2 * readTimeout)
				deployment.Spec.Template.Spec.Containers[0].Image = image
				Expect(c.Update(context.Background(), &deployment)).To(Succeed())
			}()

			req, err := http.NewRequest(http.MethodPost, "http://"+address+"/v1",
				bytes.NewReader(webhookBody(http.MethodPost, "app", "default", 42)))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+issuer.sign(nil))
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()

			body, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(body)).To(HaveSuffix("Review App URL: https://feature.example.com"))
		})

		// connect sends a request over a connection of its own
		connect := func(request string) net.Conn {
			GinkgoHelper()
			conn, err := net.Dial("tcp", address)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = conn.Close() })
			Expect(conn.SetReadDeadline(time.Now().Add(5 * time.Second))).To(Succeed())

			_, err = fmt.Fprint(conn, strings.ReplaceAll(request, "\n", "\r\n"))
			Expect(err).NotTo(HaveOccurred())
			return conn
		}

		// request sends a request, and returns the response once the webhook closes the connection
		request := func(request string) string {
			GinkgoHelper()
			response, err := io.ReadAll(connect(request))
			Expect(err).NotTo(HaveOccurred())
			return string(response)
		}

		DescribeTable("doesn't wait for the body of requests that it refuses without it",
			func(header string, status int) {
				start := time.Now()
				conn := connect("POST /v1 HTTP/1.1\nHost: webhook\nContent-Length: 1000\n" + header + "\n\n{")

				response, err := bufio.NewReader(conn).ReadString('\n')
				Expect(err).NotTo(HaveOccurred())
				Expect(time.Since(start)).To(BeNumerically("<", readTimeout/2))
				Expect(response).To(HavePrefix(fmt.Sprintf("HTTP/1.1 %d ", status)))
			},
			Entry("with an invalid ID token", "Authorization: Bearer not-a-token", http.StatusUnauthorized),
			Entry("without an ID token or signature", "Accept: */*", http.StatusUnauthorized),
		)

		DescribeTable("doesn't wait forever for a body",
			func(header func() string) {
				response := request("POST /v1 HTTP/1.1\nHost: webhook\nContent-Length: 1000\n" + header() + "\n\n{")

				Expect(response).To(HavePrefix("HTTP/1.1 40"))
				// The error has the IPs of the connection
				Expect(response).NotTo(ContainSubstring("127.0.0.1"))
				Expect(logs.last("Refused request")).To(HaveKeyWithValue("error", ContainSubstring("i/o timeout")))
			},
			Entry("from a repository that may deploy", func() string {
				return "Authorization: Bearer " + issuer.sign(nil)
			}),
			Entry("from a repository that may not deploy", func() string {
				return "Authorization: Bearer " + issuer.sign(map[string]any{"repository": "octo-org/attacker"})
			}),
			Entry("that is signed", func() string { return "X-Hub-Signature-256: sha256=" }),
		)

		DescribeTable("doesn't keep the connections of others open",
			func(method, path string, status int) {
				response := request(method + " " + path + " HTTP/1.1\nHost: webhook\n\n")

				Expect(response).To(HavePrefix(fmt.Sprintf("HTTP/1.1 %d ", status)))
			},
			Entry("that aren't authenticated", http.MethodPost, "/v1", http.StatusUnauthorized),
			Entry("that send another method", http.MethodGet, "/v1", http.StatusMethodNotAllowed),
			Entry("that request another path", http.MethodGet, "/", http.StatusNotFound),
		)
	})

	It("rejects ID tokens when the webhook has no issuer", func() {
		server.IDTokens = nil

		rec := serve(http.MethodPost, issuer.sign(nil))

		Expect(rec.Code).To(Equal(http.StatusUnauthorized))
		Expect(rec.Body.String()).To(MatchRegexp(unauthorizedResponse))
		Expect(logs.last("Refused request")).To(HaveKeyWithValue("error", ContainSubstring("deploys can't authenticate with ID tokens")))
	})

	It("rejects deploys signed with the webhook secret when it is turned off", func() {
		server.WebhookSecret = ""

		req := httptest.NewRequest(http.MethodPost, "/v1", strings.NewReader("{}"))
		req.Header.Set("X-Hub-Signature-256", "sha256=")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)

		Expect(rec.Code).To(Equal(http.StatusUnauthorized))
		Expect(rec.Body.String()).To(MatchRegexp(unauthorizedResponse))
		Expect(logs.last("Refused request")).To(And(
			HaveKeyWithValue("error", ContainSubstring("only with GitHub Actions ID tokens")),
			HaveKeyWithValue("clientIP", "192.0.2.1"),
		))
	})

	It("tries to reach the issuer again after it could not", func() {
		base := &failingTransport{}
		server.IDTokens.transport.base = base

		for range 5 {
			Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusUnauthorized))
		}
		Expect(base.requests).To(Equal(1))

		elapsed = 11 * time.Second
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusUnauthorized))
		Expect(base.requests).To(Equal(2))

		server.IDTokens.transport.base = http.DefaultTransport
		elapsed = 22 * time.Second
		Expect(serve(http.MethodPost, issuer.sign(nil)).Code).To(Equal(http.StatusCreated))
	})
})

// forbiddenResponse is the response to ID tokens of repositories that may not deploy, which doesn't tell why
const forbiddenResponse = `^Forbidden: there is no such review app, or its ReviewAppConfig doesn't allow deploys from the ` +
	`repository. The logs of the webhook tell why, for request [0-9a-f]{12}\n$`

// unauthorizedResponse is the response to requests that aren't authenticated, which doesn't tell why
const unauthorizedResponse = `^Unauthorized. The logs of the webhook tell why, for request [0-9a-f]{12}\n$`

// failingTransport is an issuer that can't be reached
type failingTransport struct {
	requests int
}

func (t *failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.requests++
	return nil, errors.New("connection refused")
}

// unsignedToken returns a JWT that claims to be signed with algorithm, but isn't
func unsignedToken(algorithm string, claims map[string]any) string {
	header, err := json.Marshal(map[string]string{"alg": algorithm, "typ": "JWT", "kid": "key"})
	Expect(err).NotTo(HaveOccurred())
	payload, err := json.Marshal(claims)
	Expect(err).NotTo(HaveOccurred())

	encode := base64.RawURLEncoding.EncodeToString
	return encode(header) + "." + encode(payload) + "." + encode([]byte("signature"))
}

// capturedLogs are the logs of the webhook in a spec
type capturedLogs struct {
	mu    sync.Mutex
	lines []string
}

// captureLogs captures the logs of the webhook until the end of the spec
func captureLogs() *capturedLogs {
	logs := &capturedLogs{}
	original := log
	log = funcr.NewJSON(func(line string) {
		logs.mu.Lock()
		defer logs.mu.Unlock()
		logs.lines = append(logs.lines, line)
	}, funcr.Options{})
	DeferCleanup(func() { log = original })
	return logs
}

// all returns the values of every line with the message
func (l *capturedLogs) all(message string) []map[string]any {
	GinkgoHelper()
	l.mu.Lock()
	defer l.mu.Unlock()

	var all []map[string]any
	for _, line := range l.lines {
		var values map[string]any
		Expect(json.Unmarshal([]byte(line), &values)).To(Succeed())
		if values["msg"] == message {
			all = append(all, values)
		}
	}
	return all
}

// last returns the values of the last line with the message
func (l *capturedLogs) last(message string) map[string]any {
	GinkgoHelper()
	all := l.all(message)
	Expect(all).NotTo(BeEmpty(), "not logged: "+message)
	return all[len(all)-1]
}

func (l *capturedLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// histogramCount returns how many values a histogram observed
func histogramCount(observer prometheus.Observer) uint64 {
	var metric dto.Metric
	Expect(observer.(prometheus.Histogram).Write(&metric)).To(Succeed())
	return metric.GetHistogram().GetSampleCount()
}
