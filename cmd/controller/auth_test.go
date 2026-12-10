package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaintainerAuth(t *testing.T) {
	if _, err := maintainerAuth("", false); err == nil {
		t.Fatal("controller should require a token by default")
	}
	token := strings.Repeat("a", 64)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	wrap, err := maintainerAuth(file, true)
	if err != nil {
		t.Fatal(err)
	}
	receiver := wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		header string
		status int
	}{
		{"", http.StatusUnauthorized},
		{"Bearer " + strings.Repeat("b", 64), http.StatusUnauthorized},
		{"Bearer " + token, http.StatusNoContent},
	} {
		r := httptest.NewRequest(http.MethodGet, "/rollout/history", nil)
		r.Header.Set("Authorization", tc.header)
		w := httptest.NewRecorder()
		receiver.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("response status = %d, want %d", w.Code, tc.status)
		}
	}
}
