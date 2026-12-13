package httpapi

import (
	"errors"
	taskenv "github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"net/http"
	"strings"
)

type frameworkImageCreateRequest struct {
	Framework  string `json:"framework"`
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
}

type frameworkImageUpdateRequest struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
}

type frameworkImageView struct {
	Framework  string `json:"framework"`
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	UpdatedAt  string `json:"updatedAt"`
}

func frameworkImageViewOf(image taskenv.FrameworkImage) frameworkImageView {
	return frameworkImageView{Framework: image.Framework, Repository: image.Repository, Tag: image.Tag, UpdatedAt: image.UpdatedAt}
}

func (s *Server) handleListFrameworkImages(w http.ResponseWriter, r *http.Request) {
	images, err := s.taskAssets.ListFrameworkImages(r.Context())
	if err != nil {
		writeFrameworkImageError(w, err)
		return
	}
	items := make([]frameworkImageView, 0, len(images))
	for _, image := range images {
		items = append(items, frameworkImageViewOf(image))
	}
	writeJSON(w, http.StatusOK, struct {
		Items []frameworkImageView `json:"items"`
	}{Items: items})
}

func (s *Server) handleCreateFrameworkImage(w http.ResponseWriter, r *http.Request) {
	var req frameworkImageCreateRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid framework image request")
		return
	}
	if strings.TrimSpace(req.Framework) == "" || strings.TrimSpace(req.Repository) == "" || strings.TrimSpace(req.Tag) == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "framework, repository and tag are required")
		return
	}
	image := taskenv.FrameworkImage{Framework: req.Framework, Repository: req.Repository, Tag: req.Tag}
	if err := s.taskAssets.CreateFrameworkImage(r.Context(), &image); err != nil {
		writeFrameworkImageError(w, err)
		return
	}
	stored, err := s.taskAssets.GetFrameworkImage(r.Context(), image.Framework)
	if err != nil {
		writeFrameworkImageError(w, err)
		return
	}
	s.recordAudit(r.Context(), "framework_image.create", "framework_image:"+image.Framework, map[string]any{"repository": image.Repository, "tag": image.Tag})
	w.Header().Set("Location", "/v1/framework-images/"+image.Framework)
	writeJSON(w, http.StatusCreated, frameworkImageViewOf(stored))
}

func (s *Server) handleGetFrameworkImage(w http.ResponseWriter, r *http.Request) {
	image, err := s.taskAssets.GetFrameworkImage(r.Context(), r.PathValue("framework"))
	if err != nil {
		writeFrameworkImageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, frameworkImageViewOf(image))
}

func (s *Server) handleUpdateFrameworkImage(w http.ResponseWriter, r *http.Request) {
	var req frameworkImageUpdateRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid framework image request")
		return
	}
	if strings.TrimSpace(req.Repository) == "" || strings.TrimSpace(req.Tag) == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "repository and tag are required")
		return
	}
	framework := r.PathValue("framework")
	image := taskenv.FrameworkImage{Framework: framework, Repository: req.Repository, Tag: req.Tag}
	if err := taskenv.ValidateFrameworkImage(&image); err != nil {
		writeFrameworkImageError(w, err)
		return
	}
	before, err := s.taskAssets.GetFrameworkImage(r.Context(), framework)
	if err != nil {
		writeFrameworkImageError(w, err)
		return
	}
	if err := s.taskAssets.UpdateFrameworkImage(r.Context(), framework, &image); err != nil {
		writeFrameworkImageError(w, err)
		return
	}
	stored, err := s.taskAssets.GetFrameworkImage(r.Context(), framework)
	if err != nil {
		writeFrameworkImageError(w, err)
		return
	}
	if before.Repository != image.Repository || before.Tag != image.Tag {
		s.recordAudit(r.Context(), "framework_image.update", "framework_image:"+framework, map[string]any{"repository": image.Repository, "tag": image.Tag})
	}
	writeJSON(w, http.StatusOK, frameworkImageViewOf(stored))
}

func (s *Server) handleDeleteFrameworkImage(w http.ResponseWriter, r *http.Request) {
	framework := r.PathValue("framework")
	if err := s.taskAssets.DeleteFrameworkImage(r.Context(), framework); err != nil {
		writeFrameworkImageError(w, err)
		return
	}
	s.recordAudit(r.Context(), "framework_image.delete", "framework_image:"+framework, map[string]any{"status": "deleted"})
	w.WriteHeader(http.StatusNoContent)
}

// New mapping inputs use INVALID_ARGUMENT without changing the older config APIs'
// CONFIG_INVALID classification. Corrupt stored values remain INTERNAL errors.
func writeFrameworkImageError(w http.ResponseWriter, err error) {
	if errors.Is(err, apperr.ErrInvalid) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid framework image")
		return
	}
	writeMappedAPIError(w, err)
}
