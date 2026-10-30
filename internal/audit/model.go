package audit

type AuditLog struct {
	ID         string `json:"id"`
	Who        string `json:"who"`
	Action     string `json:"action"`
	Target     string `json:"target"`
	DetailJSON string `json:"detail_json,omitempty"`
	CreatedAt  string `json:"created_at"`
}
