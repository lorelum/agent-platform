package service

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/lorelum/agent-platform/internal/controlplane/execution"
	"github.com/lorelum/agent-platform/internal/controlplane/native/pi"
)

func inputPath(p, top string) bool {
	return !strings.ContainsAny(p, "\\\x00") && path.Clean(p) == p && strings.HasPrefix(p, top+"/") && p != top+"/"
}

func validateCallInput(c execution.ExecutionCall, tgz []byte) error {
	wanted, callErr := callInputPaths(c)
	if err := validateInput(tgz, func(name string) {
		delete(wanted, name)
	}); err != nil {
		return err
	}
	if callErr != nil {
		return callErr
	}
	for name := range wanted {
		return reject(CodeInputPathInvalid, "input file %q must reference a regular file in the archive", name)
	}
	return nil
}

func callInputPaths(c execution.ExecutionCall) (map[string]struct{}, error) {
	if !inputPath(c.PromptFile, "inputs") {
		return nil, reject(CodeInputPathInvalid, "promptFile must reference a canonical inputs file")
	}
	wanted := map[string]struct{}{c.PromptFile: {}}
	refs, err := pi.ValidateArgs(c.PiArgs)
	for _, ref := range refs {
		if !inputPath(ref.Path, ref.Directory) {
			return nil, reject(CodeInputPathInvalid, "%s", ref.InvalidMessage)
		}
		wanted[ref.Path] = struct{}{}
	}
	if err != nil {
		var invalid *pi.ArgumentError
		if errors.As(err, &invalid) {
			code := CodeInputInvalid
			if invalid.InvalidPath {
				code = CodeInputPathInvalid
			}
			return nil, reject(code, "%s", invalid.Message)
		}
		return nil, fmt.Errorf("validate Pi arguments: %w", err)
	}
	return wanted, nil
}
