package redact

import (
	"strings"
	"testing"
)

func TestAccessLog(t *testing.T) {
	const beast = `debug 2026-12-31T10:02:22.395+0000 7f09  1 beast: 0x7f09: 192.0.2.10 - user1 [31/Dec/2026:10:02:22.300 +0000] "GET /b/o?X-Amz-Credential=AKIDEXAMPLE%2F2026&X-Amz-Signature=deadbeef&other=s3cr3t HTTP/1.1" 200 10 "https://example.com/?X-Amz-Signature=deadbeef" "agent" - latency=0.1s`
	out := AccessLog("is this ok? yes\n" + beast + "\ncanonical: X-Amz-Signature=deadbeef&x=1\nurl%3FX-Amz-Signature%3Ddeadbeef")
	for _, secret := range []string{"deadbeef", "AKIDEXAMPLE", "s3cr3t"} {
		if strings.Contains(out, secret) {
			t.Errorf("%s leaked:\n%s", secret, out)
		}
	}
	for _, keep := range []string{"is this ok? yes\n", `"GET /b/o?*** HTTP/1.1" 200 10`, "latency=0.1s", "&x=1"} {
		if !strings.Contains(out, keep) {
			t.Errorf("missing %q:\n%s", keep, out)
		}
	}
}
