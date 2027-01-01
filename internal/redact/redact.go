// Package redact removes request credentials from log lines before they are
// returned to a client.
package redact

import (
	"regexp"
	"strings"
)

var (
	queryRe = regexp.MustCompile(`\?\S*`)
	// signedParamRe matches the credentials of presigned S3 URLs and of
	// Authorization headers, also percent-encoded.
	signedParamRe = regexp.MustCompile(`(?i)\b(X-Amz-(?:Credential|Signature|Security-Token)|AWSAccessKeyId|Signature|Credential)(=|%3D)[^&\s"',]+`)
)

// SignedParams hides the values of S3 signature parameters anywhere in s.
func SignedParams(s string) string {
	if !strings.Contains(s, "=") && !strings.Contains(s, "%3") {
		return s
	}
	return signedParamRe.ReplaceAllString(s, "$1$2***")
}

// Query cuts everything after "?" in every URL of s: the query string of a
// presigned S3 URL is a credential.
func Query(s string) string {
	return SignedParams(queryRe.ReplaceAllString(s, "?***"))
}

// AccessLog applies Query to the access log lines of the Ceph Object Gateway
// ("beast: ...") in text and SignedParams to the others.
func AccessLog(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.Contains(l, "beast: ") {
			lines[i] = Query(l)
		} else {
			lines[i] = SignedParams(l)
		}
	}
	return strings.Join(lines, "\n")
}
