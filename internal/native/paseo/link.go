package paseo

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const RemoteLinkVersion = "remote-v1"
const LinkPort = 7771
const SessionTTL = 60 * time.Second
const MaintenanceTTL = 7 * time.Minute

var (
	workerIDPattern = regexp.MustCompile(`^ctr-[a-f0-9]{12}$`)
	serverIDPattern = regexp.MustCompile(`^srv_[A-Za-z0-9_-]{12}$`)
	leaseIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	ErrInvalidGrant = errors.New("invalid Paseo grant")
)

// OwnerPermissions is the original Paseo password admission role, not a CP role.
func OwnerPermissions() []string {
	return []string{"daemon.read", "daemon.manage", "tunnel.manage", "access.manage", "workspace.read", "workspace.write", "workspace.manage", "automation.manage", "hub.execute"}
}

func SchedulePermissions() []string {
	return []string{"daemon.read", "workspace.read", "workspace.write", "workspace.manage", "automation.manage"}
}

func HubPermissions() []string {
	return []string{"hub.execute"}
}

func WorkerID(host, suffix string) (string, bool) {
	id, ok := strings.CutSuffix(host, "."+suffix)
	return id, ok && workerIDPattern.MatchString(id)
}

func ValidServerID(id string) bool { return serverIDPattern.MatchString(id) }

func NewServerID() string {
	var raw [9]byte
	rand.Read(raw[:])
	return "srv_" + base64.RawURLEncoding.EncodeToString(raw[:])
}

func NewLeaseID() string {
	var raw [16]byte
	rand.Read(raw[:])
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

func ServiceDNS(id, namespace string) string { return id + "." + namespace + ".svc.cluster.local" }

type RemoteTarget struct {
	Revision           int64  `json:"revision"`
	CertFingerprint256 string `json:"certFingerprint256"`
}

type Grant struct {
	RemoteTarget      *RemoteTarget `json:"remoteTarget"`
	Version           int           `json:"version"`
	WorkerID          string        `json:"workerId"`
	PodUID            string        `json:"podUid"`
	ServerID          string        `json:"serverId"`
	PrincipalID       string        `json:"principalId"`
	Permissions       []string      `json:"permissions"`
	Purpose           string        `json:"purpose"`
	ExpiresAt         int64         `json:"expiresAt"`
	LeaseID           string        `json:"leaseId"`
	OwnerID           string        `json:"ownerId"`
	OwnerRevision     int64         `json:"ownerRevision"`
	PasswordSecretUID string        `json:"passwordSecretUid"`
}

func SignGrant(key ed25519.PrivateKey, grant Grant) (string, error) {
	return signGrant(key, grant)
}

type MaintenanceGrant struct {
	Version      int          `json:"version"`
	Purpose      string       `json:"purpose"`
	Hostname     string       `json:"hostname"`
	WorkerID     string       `json:"workerId"`
	PodUID       string       `json:"podUid"`
	ServerID     string       `json:"serverId"`
	Endpoint     string       `json:"endpoint"`
	RemoteTarget RemoteTarget `json:"remoteTarget"`
	LeaseID      string       `json:"leaseId"`
	PrincipalID  string       `json:"principalId"`
	ExpiresAt    int64        `json:"expiresAt"`
	Permissions  []string     `json:"permissions"`
}

func SignMaintenanceGrant(key ed25519.PrivateKey, grant MaintenanceGrant) (string, error) {
	return signGrant(key, grant)
}

func signGrant(key ed25519.PrivateKey, grant any) (string, error) {
	raw, err := json.Marshal(grant)
	if err != nil {
		return "", fmt.Errorf("encode Paseo grant: %w", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return payload + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(payload))), nil
}

func VerifySessionGrant(key ed25519.PublicKey, token string, now time.Time) (Grant, error) {
	return verifyGrant(key, token, "session", now)
}

func VerifyScheduleGrant(key ed25519.PublicKey, token string, now time.Time) (Grant, error) {
	return verifyGrant(key, token, "schedule", now)
}

func VerifyHubGrant(key ed25519.PublicKey, token string, now time.Time) (Grant, error) {
	return verifyGrant(key, token, "hub", now)
}

func verifyGrant(key ed25519.PublicKey, token, purpose string, now time.Time) (Grant, error) {
	var grant Grant
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || len(token) > 4096 {
		return grant, ErrInvalidGrant
	}
	encoding := base64.RawURLEncoding.Strict()
	signature, err := encoding.DecodeString(sig)
	if err != nil || encoding.EncodeToString(signature) != sig || !ed25519.Verify(key, []byte(payload), signature) {
		return grant, ErrInvalidGrant
	}
	data, err := encoding.DecodeString(payload)
	if err != nil || encoding.EncodeToString(data) != payload || json.Unmarshal(data, &grant) != nil ||
		grant.Version != 1 || grant.Purpose != purpose || grant.ExpiresAt <= now.UnixMilli() || grant.ExpiresAt > now.Add(SessionTTL).UnixMilli() ||
		!workerIDPattern.MatchString(grant.WorkerID) || !leaseIDPattern.MatchString(grant.LeaseID) || !ValidServerID(grant.ServerID) ||
		grant.PodUID == "" || grant.OwnerID == "" || grant.OwnerRevision < 1 || grant.PrincipalID != grant.OwnerID || grant.PasswordSecretUID == "" {
		return Grant{}, ErrInvalidGrant
	}
	return grant, nil
}
