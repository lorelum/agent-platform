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
	mux.HandleFunc("POST /internal/paseo/v1/remote-admit", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Mode     string `json:"mode"`
			Host     string `json:"host"`
			Password string `json:"password"`
		}
		if err := decodeLimitedJSON(w, r, &request, 8192); err != nil {
			writePaseoAdmissionError(w, errPaseoRequest)
			return
		}
		if request.Mode != "online" {
			writePaseoAdmissionError(w, &controlplane.PaseoAdmissionError{Code: "incompatible_admission_protocol"})
			return
		}
		if request.Host == "" || len(request.Host) > 253 || request.Password == "" || len(request.Password) > 1024 {
			writePaseoAdmissionError(w, errPaseoRequest)
			return
		}
		start := time.Now()
		capabilities := []string{r.Header.Get("AP-Paseo-Capabilities")}
		if r.Header.Get("AP-Paseo-Worker-Skills") == "1" {
			capabilities = append(capabilities, "worker-skills/1")
		}
		result, err := admission.Admit(r.Context(), request.Host, request.Password, capabilities...)
		if err != nil {
			var failure *controlplane.PaseoAdmissionError
			if !errors.As(err, &failure) {
				slog.Warn("Paseo admission failed", "action", "remote-admit", "elapsed", time.Since(start), "code", controlplane.PaseoTargetUnavailable, "stage", "request", "reason", "unclassified")
			} else if failure.Stage != "" {
				slog.Warn("Paseo admission failed", "action", "remote-admit", "elapsed", time.Since(start), "code", failure.Code, "stage", failure.Stage, "reason", failure.Reason)
			}
			writePaseoAdmissionError(w, err)
			return
		}
		if elapsed := time.Since(start); elapsed >= time.Second {
			slog.Info("Paseo admission completed", "action", "remote-admit", "elapsed", elapsed)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
	mux.HandleFunc("POST /internal/paseo/v1/purged-workers", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			WorkerIDs []string `json:"workerIds"`
		}
		if err := decodeLimitedJSON(w, r, &request, 32<<10); err != nil {
			writePaseoAdmissionError(w, errPaseoRequest)
			return
		}
		purged, err := admission.PurgedWorkers(r.Context(), request.WorkerIDs)
		if err != nil {
			writePaseoAdmissionError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			WorkerIDs []string `json:"workerIds"`
		}{purged})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.TLS == nil || VerifyPaseoCentral(*r.TLS) != nil {
			writePaseoAdmissionError(w, &controlplane.PaseoAdmissionError{Code: controlplane.PaseoRevoked})
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/internal/paseo/v1/worker-states" {
			streamPaseoWorkerStates(w, r, admission)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func streamPaseoWorkerStates(w http.ResponseWriter, r *http.Request, admission *controlplane.PaseoAdmission) {
	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	encoder := json.NewEncoder(w)
	send := func(data any) error {
		if err := controller.SetWriteDeadline(time.Now().Add(8 * time.Second)); err != nil {
			return err
		}
		if err := encoder.Encode(data); err != nil {
			return err
		}
		if err := controller.Flush(); err != nil {
			return err
		}
		return controller.SetWriteDeadline(time.Time{})
	}
	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()
	ctx := r.Context()
	for ctx.Err() == nil {
		// Subscribe before reading so concurrent writes force another read.
		lifecycle, pods := admission.WorkerStateChanges()
		readCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		states, err := admission.WorkerStates(readCtx)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "Read Paseo Worker states", "err", err)
			}
			return
		}
		if send(states) != nil {
			return
		}
	waitForChange:
		for {
			select {
			case <-ctx.Done():
				return
			case <-lifecycle:
				break waitForChange
			case <-pods:
				break waitForChange
			case <-keepalive.C:
				if send(nil) != nil {
					return
				}
			}
		}
	}
}

var errPaseoRequest = &controlplane.PaseoAdmissionError{Code: "invalid_request"}

func writePaseoAdmissionError(w http.ResponseWriter, err error) {
	var failure *controlplane.PaseoAdmissionError
	code, status := controlplane.PaseoTargetUnavailable, http.StatusServiceUnavailable
	if errors.As(err, &failure) {
		code = failure.Code
		switch code {
		case "invalid_request", "incompatible_admission_protocol":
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
