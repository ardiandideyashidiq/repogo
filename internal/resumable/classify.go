package resumable

import (
	"math/rand/v2"
	"strings"
	"time"
)

// ErrorKind classifies a failed git fetch command.
type ErrorKind int

const (
	// KindTransient represents network drops, EOFs, DNS/TLS glitches, stalls,
	// HTTP 429/5xx, or lock contention that should be retried.
	KindTransient ErrorKind = iota
	// KindNoFilter indicates the remote does not support --filter=blob:none.
	KindNoFilter
	// KindFatal represents unrecoverable errors (auth, 404, missing repo).
	KindFatal
)

var fatalPatterns = []string{
	"could not read username",
	"authentication failed",
	"remote helper 'sso' aborted session",
	"permission denied (publickey",
	"repository not found",
	"does not appear to be a git repository",
	"couldn't find remote ref",
	"invalid username or token",
	"403 forbidden",
	"http 403",
	"http 404",
	"404 not found",
	"requested url returned error: 404",
	"requested url returned error: 403",
	"does not exist",
}

var noFilterPatterns = []string{
	"filtering not recognized",
	"filter is not supported",
	"does not support filter",
	"uploadpack.allowfilter",
	"invalid value for filter",
}

// Classify inspects git output and exit code to decide whether to retry,
// disable partial-clone filtering, or fail fast.
func Classify(output string, exitCode int) ErrorKind {
	low := strings.ToLower(output)
	for _, p := range noFilterPatterns {
		if strings.Contains(low, p) {
			return KindNoFilter
		}
	}
	for _, p := range fatalPatterns {
		if strings.Contains(low, p) {
			// Guard against transient connection resets or timeouts that
			// happen to mention generic phrases.
			if strings.Contains(low, "connection reset") ||
				strings.Contains(low, "timed out") ||
				strings.Contains(low, "could not resolve host") {
				return KindTransient
			}
			return KindFatal
		}
	}
	// Repository URL errors are fatal only when explicitly saying not found /
	// does not exist, never for DNS/TLS/502/503 glitches.
	if strings.Contains(low, "fatal: repository '") &&
		(strings.Contains(low, "' not found") || strings.Contains(low, "' does not exist")) {
		return KindFatal
	}
	if exitCode < 0 {
		return KindFatal
	}
	return KindTransient
}

var connectErrorPatterns = []string{
	"tls connect error",
	"ssl_connect",
	"unexpected eof while reading",
	"could not resolve host",
	"failed to connect",
	"connection refused",
	"connection timed out",
	"network is unreachable",
	"temporary failure in name resolution",
	"http 429",
	"http 502",
	"http 503",
	"http 504",
}

// IsConnectError reports whether an error happened before data transfer began
// (TLS handshake drop, DNS failure, refused/unreachable, 429/5xx). For these,
// shrinking blob_batch or history_step does not help and should be skipped.
func IsConnectError(output string) bool {
	low := strings.ToLower(output)
	for _, p := range connectErrorPatterns {
		if strings.Contains(low, p) {
			return true
		}
	}
	return false
}

// NextBackoff returns the next exponential backoff duration with ±15% jitter.
func NextBackoff(cur time.Duration) time.Duration {
	if cur < InitialBackoff {
		cur = InitialBackoff
	}
	nxt := cur * 2
	if nxt > MaxBackoff {
		nxt = MaxBackoff
	}
	jitter := (rand.Float64()*2 - 1) * JitterRatio
	d := time.Duration(float64(nxt) * (1 + jitter))
	if d < 200*time.Millisecond {
		return 200 * time.Millisecond
	}
	return d
}
