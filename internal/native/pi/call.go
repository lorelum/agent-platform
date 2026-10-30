// Package pi owns Pi native invocation requirements, independent of platform storage and Kubernetes.
package pi

import (
	"fmt"
	"regexp"
	"strings"
)

var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// ArgumentError distinguishes native argument errors from invalid file references.
// The execution ingress maps these to its existing public rejection codes.
type ArgumentError struct {
	InvalidPath bool
	Message     string
}

func (e *ArgumentError) Error() string { return e.Message }

// FileReference describes a native argument's input requirement. The execution
// ingress owns canonical path validation and checking the uploaded regular file.
type FileReference struct {
	Path, Directory, InvalidMessage string
}

func fileArgument(flag, value string) bool {
	return flag == "--append-system-prompt" || flag == "--skill" || flag == "--extension" || flag == "--session" && strings.Contains(value, "/")
}

// ValidateArgs returns references parsed before any native argument error so the
// ingress can preserve request-order rejection semantics for file paths.
func ValidateArgs(args []string) ([]FileReference, error) {
	if len(args)%2 != 0 {
		return nil, &ArgumentError{Message: "piArgs must contain flag/value pairs"}
	}
	var refs []FileReference
	for i := 0; i < len(args); i += 2 {
		flag, value := args[i], args[i+1]
		if strings.ContainsRune(value, 0) {
			return refs, &ArgumentError{Message: "invalid piArgs value"}
		}
		switch flag {
		case "--append-system-prompt", "--skill", "--extension":
			refs = append(refs, FileReference{Path: value, Directory: "inputs", InvalidMessage: fmt.Sprintf("%s must reference an inputs file", flag)})
		case "--session":
			if fileArgument(flag, value) {
				refs = append(refs, FileReference{Path: value, Directory: "session", InvalidMessage: "session file must be within session"})
			} else if !sessionIDPattern.MatchString(value) {
				return refs, &ArgumentError{InvalidPath: true, Message: "invalid session ID"}
			}
		case "--thinking", "--tools":
			// Preserve native values, including extension tool patterns and empty selections.
		default:
			return refs, &ArgumentError{Message: fmt.Sprintf("piArgs flag %q is not allowed", flag)}
		}
	}
	return refs, nil
}

// WrapperArgs prepares an accepted call (including historical snapshots) without
// reinterpreting native scalar values or changing the persisted public piArgs.
func WrapperArgs(promptFile string, args []string) []string {
	out := []string{"--prompt-file", "/" + promptFile}
	for i := 0; i < len(args); i += 2 {
		flag, value := args[i], args[i+1]
		if fileArgument(flag, value) {
			value = "/" + value
		}
		out = append(out, flag, value)
	}
	return out
}
