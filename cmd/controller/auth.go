package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
)

func maintainerAuth(file string, allowLab bool) (func(http.Handler) http.Handler, error) {
	if file == "" && allowLab {
		return func(next http.Handler) http.Handler { return next }, nil
	}
	if file == "" {
		return nil, errors.New("set LEEWAY_MAINTAINER_TOKEN_FILE or explicitly enable the unauthenticated local lab")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(string(data))
	decoded, err := hex.DecodeString(token)
	if err != nil || len(decoded) != 32 {
		return nil, errors.New("maintainer token must be 64 hexadecimal characters")
	}
	want := sha256.Sum256([]byte(token))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			got := sha256.Sum256([]byte(value))
			if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="leeway"`)
				http.Error(w, "maintainer authentication required", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}
