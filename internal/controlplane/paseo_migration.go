package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/paseo"
)

var legacyPaseoStatus = &http.Client{
	Timeout:       3 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport:     &http.Transport{DisableKeepAlives: true},
}

// Observe the Pod directly and recheck its UID before using the reported identity.
func observeLegacyServerID(ctx context.Context, env *environment.Service, container environment.Container, suffix string) (string, error) {
	if container.Status != environment.StatusRunning {
		return "", fmt.Errorf("wake the legacy worker explicitly to verify its Paseo identity: %w", apperr.ErrConflict)
	}
	observation, err := env.ObserveResident(ctx, container.ID, "", false)
	pod, current := observation.CurrentPod()
	if err != nil || !current || observation.Revision != container.DesiredRevision || net.ParseIP(pod.IP) == nil {
		return "", fmt.Errorf("unique Ready legacy Pod required to verify Paseo identity: %w", apperr.ErrConflict)
	}
	password, err := env.ConnectionPassword(ctx, container.ID)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(pod.IP, "6767")+"/api/status", nil)
	if err != nil {
		return "", fmt.Errorf("construct legacy Paseo status request: %w", err)
	}
	req.Host = container.ID + "." + suffix
	req.Header.Set("Authorization", "Bearer "+password)
	res, err := legacyPaseoStatus.Do(req)
	if err != nil {
		return "", fmt.Errorf("legacy Paseo status unavailable: %w", apperr.ErrConflict)
	}
	defer res.Body.Close()
	var status struct {
		Status   string `json:"status"`
		ServerID string `json:"serverId"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&status) != nil || status.Status != "server_info" || !paseo.ValidServerID(status.ServerID) {
		return "", fmt.Errorf("legacy Paseo did not return a valid identity: %w", apperr.ErrConflict)
	}
	observation, err = env.ObserveResident(ctx, container.ID, "", false)
	latest, current := observation.CurrentPod()
	if err != nil || !current || observation.Revision != container.DesiredRevision || latest.UID != pod.UID || latest.IP != pod.IP {
		return "", fmt.Errorf("legacy Paseo Pod changed while verifying identity: %w", apperr.ErrConflict)
	}
	if err := confirmPaseoSnapshot(ctx, env, container); err != nil {
		return "", err
	}
	return status.ServerID, nil
}
