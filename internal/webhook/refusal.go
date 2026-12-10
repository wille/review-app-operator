package webhook

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/go-logr/logr"

	"github.com/wille/review-app-operator/internal/metrics"
)

// refusal is why the webhook refuses a request
type refusal struct {
	// status is the status code of the response
	status int

	// reason is the kind of refusal in the metrics
	reason string

	// message is the response, instead of err, to those who may not know why
	message string

	// err is why the request is refused
	err error
}

func (r *refusal) Error() string { return r.err.Error() }

func (r *refusal) Unwrap() error { return r.err }

// unauthorized refuses a request that isn't from anyone the webhook knows, without telling why
func unauthorized(reason string, err error) *refusal {
	return &refusal{status: http.StatusUnauthorized, reason: reason, message: "Unauthorized", err: err}
}

// forbidden refuses a request with an ID token, without telling why. The response is the same
// whether the ReviewAppConfig exists or not, as anyone can get an ID token and would learn which do
func forbidden(reason string, err error) *refusal {
	return &refusal{
		status:  http.StatusForbidden,
		reason:  reason,
		message: "Forbidden: there is no such review app, or its ReviewAppConfig doesn't allow deploys from the repository",
		err:     err,
	}
}

// explained refuses a request with the reason, for those who may deploy
func explained(status int, reason string, err error) *refusal {
	return &refusal{status: status, reason: reason, err: err}
}

// refuse logs and counts why a request is refused, and responds to it. Responses that don't tell why
// have the ID of the request, to look it up in the logs
func refuse(w http.ResponseWriter, log logr.Logger, requestID string, err error) {
	// Anyone can be refused, so don't keep their connections open, nor wait for the rest of their
	// requests
	w.Header().Set("Connection", "close")

	var refused *refusal
	if !errors.As(err, &refused) {
		log.Error(err, "Error handling request")
		http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
		return
	}

	// Not logged as an error, which logs the stack trace, as it is no error of the webhook
	log.Info("Refused request", "reason", refused.reason, "status", refused.status, "error", truncate(refused.Error()))
	metrics.Refused.WithLabelValues(refused.reason).Inc()

	if refused.message != "" {
		http.Error(w, fmt.Sprintf("%s. The logs of the webhook tell why, for request %s", refused.message, requestID), refused.status)
		return
	}
	http.Error(w, refused.Error(), refused.status)
}

// newRequestID returns a random ID for a request
func newRequestID() string {
	id := make([]byte, 6)
	_, _ = rand.Read(id)
	return hex.EncodeToString(id)
}

// requestLogger logs with the ID of the request, and where it is from
func requestLogger(r *http.Request, id string) logr.Logger {
	log := log.WithValues(
		"request", id,
		"method", truncate(r.Method),
		"clientIP", clientIP(r),
		"remoteAddr", r.RemoteAddr,
		"userAgent", truncate(r.UserAgent()),
	)

	// What clients sent, as the client IP is only as true as the proxy it is from
	if forwardedFor := r.Header.Values("X-Forwarded-For"); len(forwardedFor) > 0 {
		log = log.WithValues("forwardedFor", truncate(strings.Join(forwardedFor, ", ")))
	}

	// Finds the request in the logs of Cloudflare
	if ray := r.Header.Get("Cf-Ray"); ray != "" {
		log = log.WithValues("cfRay", truncate(ray))
	}

	return log
}

// clientIP returns the IP of the client. It is the last of X-Forwarded-For, which is the one that the
// proxy in front of the webhook added, as clients can send others themselves. Those that connect
// without the proxy, like from inside the cluster, can send any
func clientIP(r *http.Request) string {
	forwardedFor := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
	last := strings.TrimSpace(forwardedFor[strings.LastIndex(forwardedFor, ",")+1:])
	// The zones of IPv6 addresses can be any text
	if ip, err := netip.ParseAddr(last); err == nil && ip.Zone() == "" {
		return ip.Unmap().String()
	}

	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// maxLogValue limits what a request can write to the logs
const maxLogValue = 300

func truncate(value string) string {
	if len(value) <= maxLogValue {
		return value
	}
	return strings.ToValidUTF8(value[:maxLogValue], "") + "..."
}
