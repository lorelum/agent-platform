package instructions

import (
	"strings"
	"unicode/utf8"

	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
)

type Instruction struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Agent    string `json:"agent"`
	Revision int64  `json:"revision"`
	Content  string `json:"content"`
}
type InstructionOperation struct {
	ID           string `json:"id"`
	Agent        string `json:"agent"`
	Digest       string `json:"digest"`
	Clear        bool   `json:"clear"`
	Reload       bool   `json:"reload"`
	Status       string `json:"status"`
	File         string `json:"file"`
	Reason       string `json:"reason,omitempty"`
	ReloadStatus string `json:"reloadStatus,omitempty"`
}
type ContainerInstruction struct {
	Revision        int64                `json:"revision"`
	Agent           string               `json:"agent"`
	Name            string               `json:"name,omitempty"`
	PublicVersionID string               `json:"publicVersionId,omitempty"`
	Initial         bool                 `json:"initial"`
	Snapshot        *Instruction         `json:"snapshot,omitempty"`
	Operation       InstructionOperation `json:"operation"`
}

func ValidInstruction(v Instruction) bool {
	return residentagents.Default().SupportsInstructions(v.Agent) && strings.TrimSpace(v.Name) != "" && len(v.Name) <= 256 && utf8.ValidString(v.Name) && utf8.ValidString(v.Content) && len(v.Content) <= 64*1024 && !strings.ContainsRune(v.Content, 0)
}
