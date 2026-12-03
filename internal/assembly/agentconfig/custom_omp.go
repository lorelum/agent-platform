package agentconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"github.com/lorelum/agent-platform/internal/apperr"
)

const CustomOMPProvider = "ap-omp"
const CustomOMPMaxProjection = 512 << 10

var customOMPModel = regexp.MustCompile(`^[^/\s]+/\S+$`)

type CustomOMPSummary struct {
	ConfigID string `json:"configId"`
	Revision int64  `json:"revision"`
	Name     string `json:"name"`
	Model    string `json:"model"`
}

type CustomOMPBundle struct {
	Definition json.RawMessage   `json:"definition"`
	Files      map[string]string `json:"files"`
}

func (b CustomOMPBundle) Summary() (CustomOMPSummary, error) {
	var manifest struct {
		ID            string `json:"id"`
		Revision      int64  `json:"revision"`
		Name          string `json:"name"`
		Model         string `json:"model"`
		SchemaVersion int    `json:"schemaVersion"`
		Instructions  string `json:"instructions"`
	}
	if err := json.Unmarshal(b.Definition, &manifest); err != nil {
		return CustomOMPSummary{}, fmt.Errorf("decode custom OMP definition: %w", err)
	}
	if ValidateOMPConfigID(manifest.ID) != nil || manifest.Revision < 1 || manifest.Revision > 1<<53-1 || len(manifest.Name) == 0 || len(manifest.Name) > 100 || len(manifest.Model) > 160 || !customOMPModel.MatchString(manifest.Model) || manifest.SchemaVersion != 1 {
		return CustomOMPSummary{}, fmt.Errorf("invalid custom OMP definition identity or metadata: %w", apperr.ErrInvalid)
	}
	instruction := "agents/" + manifest.ID + "/" + fmt.Sprint(manifest.Revision) + "/" + manifest.Instructions
	if _, ok := b.Files[instruction]; !ok || !fs.ValidPath(manifest.Instructions) || manifest.Instructions == "." {
		return CustomOMPSummary{}, fmt.Errorf("custom OMP instructions must be included: %w", apperr.ErrInvalid)
	}
	root := "agents/" + manifest.ID + "/" + fmt.Sprint(manifest.Revision) + "/"
	for name := range b.Files {
		if !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00") ||
			(!strings.HasPrefix(name, root) && !strings.HasPrefix(name, "assembly/")) || name == root+"agent.yml" || name == root+"agent.yaml" {
			return CustomOMPSummary{}, fmt.Errorf("invalid custom OMP bundle path: %w", apperr.ErrInvalid)
		}
	}
	return CustomOMPSummary{ConfigID: manifest.ID, Revision: manifest.Revision, Name: manifest.Name, Model: manifest.Model}, nil
}

func ParseCustomOMPBundle(raw []byte) (CustomOMPBundle, error) {
	var bundle CustomOMPBundle
	if len(raw) > CustomOMPMaxProjection {
		return bundle, fmt.Errorf("custom OMP bundle exceeds projection limit: %w", apperr.ErrInvalid)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&bundle); err != nil || !json.Valid(raw) {
		return bundle, fmt.Errorf("invalid custom OMP bundle JSON: %w", apperr.ErrInvalid)
	}
	_, err := bundle.Summary()
	return bundle, err
}
