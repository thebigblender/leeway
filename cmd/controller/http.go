package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"regexp"
	"time"

	"github.com/thebigblender/leeway/internal/postgresstore"
	"github.com/thebigblender/leeway/internal/rollout"
)

var versionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func handler(controller *rollout.Controller, history *postgresstore.Store) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /rollout", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		state, err := controller.Status(ctx)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, state)
	})
	mux.HandleFunc("GET /rollout/history", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("rollout_id")
		if id != "" && !versionPattern.MatchString(id) {
			http.Error(w, "invalid rollout ID", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		events, err := history.History(ctx, id)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, events)
	})
	for _, action := range []string{"start", "advance", "abort"} {
		mux.HandleFunc("POST /rollout/"+action, func(w http.ResponseWriter, r *http.Request) {
			mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if mediaType != "application/json" {
				http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
				return
			}
			var request struct {
				Revision int64  `json:"revision"`
				Version  string `json:"version,omitempty"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&request); err != nil || decoder.Decode(new(any)) != io.EOF ||
				request.Revision < 1 || (action == "start" && !versionPattern.MatchString(request.Version)) ||
				(action != "start" && request.Version != "") {
				http.Error(w, "provide the current positive revision and, for start, a valid version", http.StatusBadRequest)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			plan, err := controller.Command(ctx, action, request.Revision, request.Version)
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusAccepted, plan)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != listenAddress {
			http.Error(w, "unexpected Host", http.StatusBadRequest)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func writeError(w http.ResponseWriter, err error) {
	if errors.Is(err, rollout.ErrConflict) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	log.Printf("rollout API: %v", err)
	http.Error(w, "rollout state unavailable", http.StatusServiceUnavailable)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("write rollout API response: %v", err)
	}
}
