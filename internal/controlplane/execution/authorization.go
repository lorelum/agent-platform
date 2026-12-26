package execution

import "time"

// Authorization is the fixed request budget registered for one accepted execution.
// Its lifetime belongs to the gateway process; it is not execution phase state.
type Authorization struct {
	TokenSHA256   string
	Protocols     []string
	Models        []string
	MaxRequests   int
	MaxConcurrent int
	ExpiresAt     time.Time
}
