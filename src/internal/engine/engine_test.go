package engine

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOpenCodeAuthorizedAcceptsCookieAndAuthorization(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/info" {
			http.NotFound(w, r)
			return
		}
		if r.Host != "yeh-voice.example.opentunnel.xyz" {
			http.Error(w, "host not preserved", http.StatusBadRequest)
			return
		}
		creds := r.Header.Get("Authorization") == "Basic dG9r" || r.Header.Get("Cookie") == "opencode_session_1=tok"
		if !creds {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"_tag":"UnauthorizedError","message":"Authentication required"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"2.6.7"}`))
	}))
	defer up.Close()

	cases := []struct {
		name    string
		headers map[string]string
		want    bool
	}{
		{"none", nil, false},
		{"experimental 2.4 cookie", map[string]string{"Cookie": "opencode_session_1=tok"}, true},
		{"2.6 authorization", map[string]string{"Authorization": "Basic dG9r"}, true},
		{"wrong credentials", map[string]string{"Authorization": "Basic bm9wZQ=="}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "https://yeh-voice.example.opentunnel.xyz/__voice/push/status", nil)
			req.Host = "yeh-voice.example.opentunnel.xyz"
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			if got := opencodeAuthorized(req, up.URL); got != tc.want {
				t.Fatalf("opencodeAuthorized = %v, want %v", got, tc.want)
			}
		})
	}
}
