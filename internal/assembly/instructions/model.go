package instructions

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

type Instruction struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Agent    string `json:"agent"`
	Revision int64  `json:"revision"`
	Content  string `json:"content"`
}
type InstructionOperation struct {
	ID       string          `json:"id"`
	Agent    string          `json:"agent"`
	Digest   string          `json:"digest"`
	Clear    bool            `json:"clear"`
	Reload   bool            `json:"reload"`
	Status   string          `json:"status"`
	File     string          `json:"file"`
	Reason   string          `json:"reason,omitempty"`
	Native   json.RawMessage `json:"native,omitempty"`
	Adoption string          `json:"adoption"`
}
type ContainerInstruction struct {
	Revision  int64                `json:"revision"`
	Agent     string               `json:"agent"`
	Initial   bool                 `json:"initial"`
	Snapshot  *Instruction         `json:"snapshot,omitempty"`
	Operation InstructionOperation `json:"operation"`
}

func ValidInstruction(v Instruction) bool {
	return (v.Agent == "codex" || v.Agent == "omp") && strings.TrimSpace(v.Name) != "" && len(v.Name) <= 256 && utf8.ValidString(v.Name) && utf8.ValidString(v.Content) && len(v.Content) <= 64*1024 && !strings.ContainsRune(v.Content, 0)
}
