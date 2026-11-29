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
		case controlplane.PaseoTargetUnavailable, controlplane.PaseoMaintenance:
			return http.StatusServiceUnavailable, e.Code
		}
	}
	return http.StatusServiceUnavailable, controlplane.PaseoTemporary
}

// NewPaseoInternalHandler is mounted only on the dedicated mTLS listener.
func NewPaseoInternalHandler(link *controlplane.PaseoLink) http.Handler {
	mux := http.NewServeMux()
	paseoPost(mux, "remote-admit", func(ctx context.Context, in struct {
		Host     string `json:"host"`
		Password string `json:"password"`
	}) (controlplane.PaseoRoute, error) {
		if len(in.Host) == 0 || len(in.Host) > 253 || len(in.Password) == 0 || len(in.Password) > 1024 {
			return controlplane.PaseoRoute{}, errInvalidPaseoRequest
		}
		return link.AdmitRemote(ctx, in.Host, in.Password)
	})
	paseoPost(mux, "remote-renew", func(ctx context.Context, in struct {
		Grant string `json:"grant"`
	}) (controlplane.PaseoRoute, error) {
		if len(in.Grant) == 0 || len(in.Grant) > 4096 {
			return controlplane.PaseoRoute{}, errInvalidPaseoRequest
		}
		return link.RenewRemote(ctx, in.Grant)
	})
	type scheduleHosts struct {
		Hosts []string `json:"hosts"`
	}
	paseoPost(mux, "schedule-hosts", func(ctx context.Context, in *struct{}) (scheduleHosts, error) {
		if in == nil {
			return scheduleHosts{}, errInvalidPaseoRequest
		}
		hosts, err := link.ListScheduleHosts(ctx)
		return scheduleHosts{Hosts: hosts}, err
	})
	for _, background := range [...]struct {
		admitAction, renewAction string
		admit, renew             func(context.Context, string) (controlplane.PaseoRoute, error)
	}{
		{"schedule-admit", "schedule-renew", link.AdmitSchedule, link.RenewSchedule},
		{"hub-admit", "hub-renew", link.AdmitHub, link.RenewHub},
	} {
		paseoPost(mux, background.admitAction, func(ctx context.Context, in struct {
			Hostname string `json:"hostname"`
		}) (controlplane.PaseoRoute, error) {
			if len(in.Hostname) == 0 || len(in.Hostname) > 253 {
				return controlplane.PaseoRoute{}, errInvalidPaseoRequest
			}
			return background.admit(ctx, in.Hostname)
		})
		paseoPost(mux, background.renewAction, func(ctx context.Context, in struct {
			Grant string `json:"grant"`
		}) (controlplane.PaseoRoute, error) {
			if len(in.Grant) == 0 || len(in.Grant) > 4096 {
				return controlplane.PaseoRoute{}, errInvalidPaseoRequest
			}
			return background.renew(ctx, in.Grant)
		})
	}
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

func paseoPost[T, R any](mux *http.ServeMux, action string, f func(context.Context, T) (R, error)) {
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
