package execution

import "time"

// Authorization is the fixed request budget registered for one accepted execution.
// Its lifetime belongs to the gateway process; it is not execution phase state.
type Authorization struct {
	TokenSHA256   string    `json:"tokenSha256"`
	Protocols     []string  `json:"protocols"`
	Models        []string  `json:"models"`
	MaxRequests   int       `json:"maxRequests"`
	MaxConcurrent int       `json:"maxConcurrent"`
	ExpiresAt     time.Time `json:"expiresAt"`
}
