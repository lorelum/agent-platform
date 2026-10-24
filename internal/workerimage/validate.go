// Package workerimage validates framework keys and pinned worker image coordinates.
// Validation is independent of Kubernetes so storage, API and provisioning share
// one admission rule.
package workerimage

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

var ErrInvalid = errors.New("workerimage: invalid image or framework")

var (
	frameworkPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	tagPattern       = regexp.MustCompile(`^baseline-v[0-9]+\.[0-9]+$`)
	// Docker repository path components; a registry port is allowed only in
	// the host segment before the first slash.
	componentPattern = regexp.MustCompile(`^[a-z0-9]+(?:[._-]+[a-z0-9]+)*$`)
	hostPattern      = regexp.MustCompile(`^[a-z0-9]+(?:[.-][a-z0-9]+)*$`)
	portPattern      = regexp.MustCompile(`^[0-9]+$`)
)

func ValidateFramework(framework string) error {
	if !frameworkPattern.MatchString(framework) {
		return fmt.Errorf("%w: framework %q must match ^[a-z][a-z0-9-]{0,62}$", ErrInvalid, framework)
	}
	return nil
}

// IsResidentAgent reports whether the name is a known resident agent asset.
// Static fixed lookup: keep it a switch, not a mutable registry.
func IsResidentAgent(name string) bool {
	switch name {
	case "codex", "omp":
		return true
	}
	return false
}

// Validate rejects tag/digest in repository, credentials, URL schemes, and
// whitespace/control characters. Tag remains pinned to the shared release form.
func Validate(repository, tag string) error {
	if !tagPattern.MatchString(tag) {
		return fmt.Errorf("%w: tag must be baseline-vX.Y", ErrInvalid)
	}
	if repository == "" || strings.Contains(repository, "@") {
		return fmt.Errorf("%w: repository is empty or contains credentials/digest", ErrInvalid)
	}
	for _, r := range repository {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%w: repository contains whitespace or control character", ErrInvalid)
		}
	}
	if strings.Contains(repository, "://") || strings.ContainsAny(repository, "?#\\") {
		return fmt.Errorf("%w: repository contains URL syntax", ErrInvalid)
	}
	parts := strings.Split(repository, "/")
	for i, part := range parts {
		if i == 0 && strings.Contains(part, ":") {
			host, port, ok := strings.Cut(part, ":")
			if !ok || len(parts) < 2 || !hostPattern.MatchString(host) || !portPattern.MatchString(port) {
				return fmt.Errorf("%w: repository has invalid registry host:port", ErrInvalid)
			}
			continue
		}
		if !componentPattern.MatchString(part) {
			return fmt.Errorf("%w: repository has invalid component", ErrInvalid)
		}
	}
	return nil
}
