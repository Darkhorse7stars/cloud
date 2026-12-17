package secret

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestWorkloadTokenFileNeverContainsAssertionAndRefusesShortExpiry(t *testing.T) {
	for _, ttl := range []int{3600, 60} {
		t.Run(strconv.Itoa(ttl), func(t *testing.T) {
			stand(t, func(w http.ResponseWriter, r *http.Request) {
				r.ParseForm()
				if r.Form.Get("assertion") != "assertion.jwt" {
					t.Fatal("wrong workload assertion")
				}
				json.NewEncoder(w).Encode(map[string]any{"access_token": "eyNative.e30.signature", "expires_in": ttl})
			}, func(http.ResponseWriter, *http.Request) { t.Fatal("token exchange must not use KMS") })
			path := t.TempDir() + "/token"
			err := Run(t.Context(), []string{"token", "--out", path})
			if ttl < 1800 {
				if err == nil {
					t.Fatal("short expiry admitted")
				}
				if _, e := os.Stat(path); !os.IsNotExist(e) {
					t.Fatal("refused token reached a file")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b, e := os.ReadFile(path)
			if e != nil || string(b) != "eyNative.e30.signature" || strings.Contains(string(b), "assertion") {
				t.Fatal("wrong token file")
			}
			st, _ := os.Stat(path)
			if st.Mode().Perm() != 0400 {
				t.Fatal("token file must be owner read only")
			}
		})
	}
}

func TestWorkloadTokenRejectsUnknownFlags(t *testing.T) {
	path := t.TempDir() + "/token"
	if err := Run(t.Context(), []string{"token", "--out", path, "--forge-reader", "https://factory.hanzo.ai"}); err == nil {
		t.Fatal("unknown legacy flag must be rejected")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("token file must not be written when flag parsing fails")
	}
}
