package httpapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane"
)

const paseoCentralIdentity = "spiffe://agent-platform/paseo-admission/central"

// VerifyPaseoCentral runs after TLS has verified the dedicated client CA.
func VerifyPaseoCentral(state tls.ConnectionState) error {
	if len(state.VerifiedChains) != 0 && len(state.PeerCertificates) != 0 {
		leaf := state.PeerCertificates[0]
		if !leaf.IsCA && len(leaf.URIs) == 1 && leaf.URIs[0].String() == paseoCentralIdentity {
			return nil
		}
	}
	return errors.New("Paseo admission requires the Central service identity")
}

// NewPaseoAdmissionHandler serves only the dedicated, mTLS-authenticated listener.
func NewPaseoAdmissionHandler(admission *controlplane.PaseoAdmission) http.Handler {
	mux := http.NewServeMux()
	paseoPost(mux, "remote-admit", func(ctx context.Context, request struct {
		Host     string `json:"host"`
		Password string `json:"password"`
	}) (controlplane.PaseoLease, error) {
		if request.Host == "" || len(request.Host) > 253 || request.Password == "" || len(request.Password) > 1024 {
			return controlplane.PaseoLease{}, errPaseoRequest
		}
		return admission.Admit(ctx, request.Host, request.Password)
	})
	paseoPost(mux, "remote-renew", func(ctx context.Context, request struct {
		Grant string `json:"grant"`
	}) (controlplane.PaseoLease, error) {
		if !validPaseoToken(request.Grant) {
			return controlplane.PaseoLease{}, errPaseoRequest
		}
		return admission.Renew(ctx, request.Grant)
	})
	paseoPost(mux, "schedule-authorize", func(ctx context.Context, request paseoScheduleRequest) (paseoScheduleProof, error) {
		if !request.valid() {
			return paseoScheduleProof{}, errPaseoRequest
		}
		proof, err := admission.AuthorizeSchedule(ctx, request.Grant, request.ScheduleID)
		return paseoScheduleProof{Grant: proof}, err
	})
	paseoPost(mux, "schedule-admit", func(ctx context.Context, request paseoScheduleRequest) (controlplane.PaseoLease, error) {
		if !request.valid() {
			return controlplane.PaseoLease{}, errPaseoRequest
		}
		return admission.AdmitSchedule(ctx, request.Grant, request.ScheduleID)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.TLS == nil || VerifyPaseoCentral(*r.TLS) != nil {
			writePaseoAdmissionError(w, &controlplane.PaseoAdmissionError{Code: controlplane.PaseoRevoked})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

type paseoScheduleRequest struct {
	Grant      string `json:"grant"`
	ScheduleID string `json:"scheduleId"`
}

type paseoScheduleProof struct {
	Grant string `json:"grant"`
}

func (r paseoScheduleRequest) valid() bool {
	return validPaseoToken(r.Grant) && r.ScheduleID != "" && len(r.ScheduleID) <= 128
}

func validPaseoToken(token string) bool { return token != "" && len(token) <= 4096 }

var errPaseoRequest = &controlplane.PaseoAdmissionError{Code: "invalid_request"}

func paseoPost[T, R any](mux *http.ServeMux, action string, f func(context.Context, T) (R, error)) {
	mux.HandleFunc("POST /internal/paseo/v1/"+action, func(w http.ResponseWriter, r *http.Request) {
		var data T
		if err := decodeLimitedJSON(w, r, &data, 8192); err != nil {
			writePaseoAdmissionError(w, errPaseoRequest)
			return
		}
		start := time.Now()
		result, err := f(r.Context(), data)
		if err != nil {
			var failure *controlplane.PaseoAdmissionError
			if !errors.As(err, &failure) {
				slog.Warn("Paseo admission failed", "action", action, "elapsed", time.Since(start), "code", controlplane.PaseoTargetUnavailable, "stage", "request", "reason", "unclassified")
			} else if failure.Stage != "" {
				slog.Warn("Paseo admission failed", "action", action, "elapsed", time.Since(start), "code", failure.Code, "stage", failure.Stage, "reason", failure.Reason)
			}
			writePaseoAdmissionError(w, err)
			return
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			slog.Info("Paseo admission completed", "action", action, "elapsed", elapsed)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
}

func writePaseoAdmissionError(w http.ResponseWriter, err error) {
	var failure *controlplane.PaseoAdmissionError
	code, status := controlplane.PaseoTargetUnavailable, http.StatusServiceUnavailable
	if errors.As(err, &failure) {
		code = failure.Code
		switch code {
		case "invalid_request":
			status = http.StatusBadRequest
		case controlplane.PaseoInvalidCredentials:
			status = http.StatusUnauthorized
		case controlplane.PaseoRevoked:
			status = http.StatusForbidden
		case controlplane.PaseoUnknownWorker:
			status = http.StatusNotFound
		case controlplane.PaseoReleased, controlplane.PaseoTargetChanged:
			status = http.StatusConflict
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code string `json:"code"`
	}{code})
}
