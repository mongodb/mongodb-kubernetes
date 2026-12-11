package util

import (
	"context"
	"crypto/md5" //nolint //Part of the algorithm
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/blang/semver"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/mongodb/mongodb-kubernetes/pkg/util/stringutil"
)

// ************** This is a file containing any general "algorithmic" or "util" functions used by other packages

// NormalizeName returns a string that conforms to RFC-1123.
func NormalizeName(name string) string {
	if errs := validation.IsDNS1123Subdomain(name); len(errs) == 0 {
		return name
	}

	name = strings.ToLower(name)
	re := regexp.MustCompile("[^a-z0-9-]+")
	name = re.ReplaceAllString(name, "-")

	re = regexp.MustCompile(`\-+`)
	name = re.ReplaceAllString(name, "-")

	name = strings.Trim(name, "-")

	if len(name) > validation.DNS1123SubdomainMaxLength {
		name = name[0:validation.DNS1123SubdomainMaxLength]
	}
	return name
}

// GenerateNameWithHash appends a stable 16-hex suffix derived from identity to a
// normalized base. The suffix makes the name unique across owners that could
// otherwise produce the same base. The base is truncated and trimmed so the
// result stays a valid DNS subdomain.
func GenerateNameWithHash(base, identity string) string {
	sum := sha256.Sum256([]byte(identity))
	suffix := hex.EncodeToString(sum[:8])
	maxBase := validation.DNS1123SubdomainMaxLength - 1 - len(suffix)

	base = strings.Trim(base, "-.")
	if len(base) > maxBase {
		base = strings.Trim(base[:maxBase], "-.")
	}
	return base + "-" + suffix
}

// FindLeftDifference finds the difference between arrays of string - the elements that are present in "left" but absent
// in "right" array
func FindLeftDifference(left, right []string) []string {
	ans := make([]string, 0)
	for _, v := range left {
		if !stringutil.Contains(right, v) {
			ans = append(ans, v)
		}
	}
	return ans
}

func GetOwnershipLabels(stsLabels map[string]string) map[string]string {
	labels := make(map[string]string)
	if len(stsLabels) == 0 {
		return labels
	}

	for _, key := range mongoDBOwnerLabels {
		if stsLabels[key] != "" {
			labels[key] = stsLabels[key]
		}
	}

	return labels
}

// StripOwnerLabels removes all resource-owner labels from user-supplied labels
func StripOwnerLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}

	stripped := make(map[string]string, len(labels))
	for key, value := range labels {
		if !slices.Contains(mongoDBOwnerLabels, key) {
			stripped[key] = value
		}
	}

	if len(stripped) == 0 {
		return nil
	}

	return stripped
}

func StripEnt(version string) string {
	return strings.Trim(version, "-ent")
}

// DoAndRetry performs the task 'f' until it returns true or 'count' retrials are executed. Sleeps for 'interval' seconds
// between retries. String return parameter contains the fail message that is printed in case of failure.
// Gives up as soon as ctx is done, without waiting out the interval.
// Once ctx is done, f is never invoked again, and if ctx is already done on entry the context error is
// returned as the fail message.
func DoAndRetry(ctx context.Context, f func() (string, bool), log *zap.SugaredLogger, count, interval int) (bool, string) {
	var ok bool
	var msg string
	// count may be zero (retry counts come from unclamped env vars), in which case the loop is never entered
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr.Error()
	}
	for i := range count {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if msg == "" {
				msg = ctxErr.Error()
			}
			return false, msg
		}
		msg, ok = f()
		if ok {
			return true, msg
		}
		if msg != "" {
			msg += "."
		}
		log.Debugf("%s Retrying %d/%d (waiting for %d more seconds)", msg, i+1, count, interval)
		timer := time.NewTimer(time.Duration(interval) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, msg
		case <-timer.C:
		}
	}
	return false, msg
}

func ReadOrCreateMap(m map[string]any, key string) map[string]any {
	if _, ok := m[key]; !ok {
		m[key] = make(map[string]any)
	}
	return m[key].(map[string]any)
}

func CompareVersions(version1, version2 string) (int, error) {
	v1, err := semver.Make(version1)
	if err != nil {
		return 0, err
	}
	v2, err := semver.Make(version2)
	if err != nil {
		return 0, err
	}
	return v1.Compare(v2), nil
}

func MajorMinorVersion(version string) (string, semver.Version, error) {
	v1, err := semver.Make(version)
	if err != nil {
		return "", v1, nil
	}
	return fmt.Sprintf("%d.%d", v1.Major, v1.Minor), v1, nil
}

// ************ Different functions to work with environment variables **************

func MaxInt(x, y int) int {
	if x > y {
		return x
	}
	return y
}

// ************ Different string/array functions **************
//
// Helper functions to check and remove string from a slice of strings.
//

// MD5Hex computes the MDB checksum of the given string as per https://golang.org/pkg/crypto/md5/
func MD5Hex(s string) string {
	h := md5.New() //nolint //This is part of the HTTP Digest Authentication mechanism.
	h.Write([]byte(s))
	return hex.EncodeToString(h.Sum(nil))
}

// RedactMongoURI will strip the password out of the MongoURI and replace it with the text "<redacted>"
func RedactMongoURI(uri string) string {
	if !strings.Contains(uri, "@") {
		return uri
	}
	re := regexp.MustCompile("(mongodb://.*:)(.*)(@.*:.*)")
	return re.ReplaceAllString(uri, "$1<redacted>$3")
}

// Transform converts a slice of objects to a new slice containing objects returned from f.
// It is useful for simple slice transformations that otherwise require declaring a new slice var and for loop.
//
// Example:
//
//	 processHostnames := util.Transform(ac.Processes, func(obj automationconfig.Process) string {
//		  return obj.HostName
//	 })
func Transform[T any, U any](objs []T, f func(obj T) U) []U {
	result := make([]U, len(objs))
	for i := range objs {
		result[i] = f(objs[i])
	}
	return result
}

// TransformToMap converts a slice of objects to a map with key values returned from f.
func TransformToMap[T any, K comparable, V any](objs []T, f func(obj T, idx int) (K, V)) map[K]V {
	result := make(map[K]V, len(objs))
	for i := range objs {
		k, v := f(objs[i], i)
		result[k] = v
	}
	return result
}

// ParseURL checks if the given string is a valid URL and returns the parsed URL if valid.
func ParseURL(str string) (*url.URL, error) {
	if strings.TrimSpace(str) == "" {
		return nil, fmt.Errorf("empty URL")
	}

	u, err := url.Parse(str)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}

	if u.Scheme == "" {
		return nil, fmt.Errorf("missing URL scheme: %s", str)
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("invalid URL scheme (http or https): %s", str)
	}

	if u.Host == "" {
		return nil, fmt.Errorf("missing URL host: %s", str)
	}

	// u.Host can be non-empty with an empty hostname (e.g. "http://:8080"), which would
	// pass an addressless URL to the HTTP client.
	if u.Hostname() == "" {
		return nil, fmt.Errorf("missing URL hostname: %s", str)
	}

	return u, nil
}

// IsPOSIXAbsolutePath reports whether p is safe to treat as a fixed in-container
// path: it uses forward-slash semantics (as in Linux containers and URLs), is
// absolute, and does not contain ".." (path.IsAbs alone still allows "/etc/../foo").
// Use this instead of filepath.IsAbs, which follows the operator host OS.
func IsPOSIXAbsolutePath(p string) bool {
	return path.IsAbs(p) && !strings.Contains(p, "..")
}

// ContainsLineBreakOrNUL reports whether s would add an extra line to an agent settings file.
func ContainsLineBreakOrNUL(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}
