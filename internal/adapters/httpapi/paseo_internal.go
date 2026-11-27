package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane"
)

func paseoStatus(err error) (int, string) {
	var e *controlplane.PaseoError
	if errors.As(err, &e) {
		switch e.Code {
		case controlplane.PaseoInvalidRequest:
			return http.StatusBadRequest, e.Code
		case controlplane.PaseoInvalidCredentials:
			return http.StatusUnauthorized, e.Code
		case controlplane.PaseoRevoked:
			return http.StatusForbidden, e.Code
		case controlplane.PaseoUnknownWorker:
			return http.StatusNotFound, e.Code
		case controlplane.PaseoTargetChanged:
			return http.StatusConflict, e.Code
		case controlplane.PaseoTargetUnavailable:
			return http.StatusServiceUnavailable, e.Code
		}
	}
	return http.StatusServiceUnavailable, controlplane.PaseoTemporary
}

// NewPaseoInternalHandler is mounted only on the dedicated mTLS listener.
func NewPaseoInternalHandler(link *controlplane.PaseoLink) http.Handler {
	mux := http.NewServeMux()
	paseoPost(mux, "admit", func(ctx context.Context, in struct{ Host, Password string }) (controlplane.PaseoRoute, error) {
		if len(in.Host) == 0 || len(in.Host) > 253 || len(in.Password) == 0 || len(in.Password) > 1024 {
			return controlplane.PaseoRoute{}, errInvalidPaseoRequest
		}
		return link.Admit(ctx, in.Host, in.Password)
	})
	paseoPost(mux, "resolve-route", func(ctx context.Context, in struct{ Host, Purpose string }) (controlplane.PaseoRoute, error) {
		if len(in.Host) == 0 || len(in.Host) > 253 {
			return controlplane.PaseoRoute{}, errInvalidPaseoRequest
		}
		return link.ResolveRoute(ctx, in.Host, in.Purpose)
	})
	paseoPost(mux, "renew", func(ctx context.Context, in struct{ Grant string }) (controlplane.PaseoRoute, error) {
		if len(in.Grant) == 0 || len(in.Grant) > 4096 {
			return controlplane.PaseoRoute{}, errInvalidPaseoRequest
		}
		return link.Renew(ctx, in.Grant)
	})
	mux.HandleFunc("POST /internal/paseo/v1/restart-runtime", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Grant         string `json:"grant"`
			RequestID     string `json:"requestId"`
			KillTerminals bool   `json:"killTerminals"`
		}
		if decodeLimitedJSON(w, r, &in, 8192) != nil || len(in.Grant) == 0 || len(in.Grant) > 4096 || len(in.RequestID) == 0 || len(in.RequestID) > 256 {
			writePaseoError(w, errInvalidPaseoRequest)
			return
		}
		if err := link.RestartRuntime(r.Context(), in.Grant, in.RequestID, in.KillTerminals); err != nil {
			writePaseoError(w, err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if link == nil || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
			writePaseoError(w, &controlplane.PaseoError{Code: controlplane.PaseoRevoked})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

var errInvalidPaseoRequest = &controlplane.PaseoError{Code: controlplane.PaseoInvalidRequest}

func paseoPost[T any](mux *http.ServeMux, action string, f func(context.Context, T) (controlplane.PaseoRoute, error)) {
	mux.HandleFunc("POST /internal/paseo/v1/"+action, func(w http.ResponseWriter, r *http.Request) {
		var in T
		if decodeLimitedJSON(w, r, &in, 8192) != nil {
			writePaseoError(w, errInvalidPaseoRequest)
			return
		}
		out, err := f(r.Context(), in)
		if err != nil {
			writePaseoError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
}

func writePaseoError(w http.ResponseWriter, err error) {
	status, code := paseoStatus(err)
	writeJSON(w, status, struct {
		Code string `json:"code"`
	}{code})
}
