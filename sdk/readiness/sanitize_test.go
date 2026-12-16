package readiness

import (
	"errors"
	"strings"
	"testing"
)

func TestSanitizeErrorRedactsSecretsAndBoundsLength(t *testing.T) {
	resetDegradedForTest()
	t.Cleanup(resetDegradedForTest)

	raw := errors.New("Head https://s3admin:supersecret123@s3.internal:9000/base?X-Amz-Signature=deadbeef&token=tok_live_999: Authorization: Bearer eyJhbGciOi.payload.sig failed\nnewline")
	got := SanitizeError(raw)
	for _, leak := range []string{"s3admin", "supersecret123", "deadbeef", "tok_live_999", "eyJhbGciOi"} {
		if strings.Contains(got, leak) {
			t.Fatalf("SanitizeError leaked %q in %q", leak, got)
		}
	}
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("SanitizeError retained newline in %q", got)
	}

	Degraded("base", raw)
	if stored := Degradations()["base"]; strings.Contains(stored, "supersecret123") {
		t.Fatalf("Degradations() stored unredacted secret: %q", stored)
	}

	long := errors.New(strings.Repeat("a", maxSanitizedErrLen+50))
	if trunc := SanitizeError(long); len(trunc) != maxSanitizedErrLen+3 || !strings.HasSuffix(trunc, "...") {
		t.Fatalf("long error len=%d suffix=%q, want bounded", len(trunc), trunc[len(trunc)-3:])
	}
}
