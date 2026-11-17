package skills

import (
	"encoding/json"
)

type Skill struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Directory string          `json:"directory"`
	Revision  int64           `json:"revision"`
	Digest    string          `json:"digest"`
	Source    json.RawMessage `json:"source"`
	Content   []byte          `json:"-"`
}
type SkillTemplate struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Revision int64    `json:"revision"`
	Members  []string `json:"members"`
}
type SkillMember struct {
	ID        string `json:"id"`
	Directory string `json:"directory"`
	Revision  int64  `json:"revision"`
	Digest    string `json:"digest"`
}
type SkillSnapshot struct {
	TemplateID       string        `json:"templateId"`
	TemplateRevision int64         `json:"templateRevision"`
	Members          []SkillMember `json:"members"`
	Digest           string        `json:"digest"`
	Package          string        `json:"-"`
}
type SkillOutcome struct {
	Directory string `json:"directory"`
	Action    string `json:"action"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}
type SkillOperation struct {
	ID           string         `json:"id"`
	Digest       string         `json:"digest"`
	Status       string         `json:"status"`
	Reload       bool           `json:"reload"`
	Items        []SkillOutcome `json:"items"`
	ReloadStatus string         `json:"reloadStatus,omitempty"`
	Reason       string         `json:"reason,omitempty"`
}
type SkillInitialization struct {
	Snapshot SkillSnapshot `json:"snapshot"`
	ID       string        `json:"id"`
	Status   string        `json:"status"`
	Package  string        `json:"package,omitempty"`
}
type ContainerSkills struct {
	Revision       int64                `json:"revision"`
	Directories    []string             `json:"directories"`
	PublicVersions map[string]string    `json:"publicVersions,omitempty"`
	Initial        *SkillInitialization `json:"initial,omitempty"`
	Operation      *SkillOperation      `json:"operation,omitempty"`
}
