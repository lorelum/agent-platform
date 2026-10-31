package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/lorelum/agent-platform/internal/execution"
	"github.com/lorelum/agent-platform/internal/native/pi"
)

func inputPath(p, top string) bool {
	return !strings.ContainsAny(p, "\\\x00") && path.Clean(p) == p && strings.HasPrefix(p, top+"/") && p != top+"/"
}

func validateCallInput(c execution.ExecutionCall, tgz []byte) error {
	wanted := map[string]bool{}
	if !inputPath(c.PromptFile, "inputs") {
		return reject(CodeInputPathInvalid, "promptFile must reference a canonical inputs file")
	}
	wanted[c.PromptFile] = false
	refs, err := pi.ValidateArgs(c.PiArgs)
	for _, ref := range refs {
		if !inputPath(ref.Path, ref.Directory) {
			return reject(CodeInputPathInvalid, "%s", ref.InvalidMessage)
		}
		wanted[ref.Path] = false
	}
	if err != nil {
		var invalid *pi.ArgumentError
		if errors.As(err, &invalid) {
			code := CodeInputInvalid
			if invalid.InvalidPath {
				code = CodeInputPathInvalid
			}
			return reject(code, "%s", invalid.Message)
		}
		return fmt.Errorf("validate Pi arguments: %w", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return fmt.Errorf("open validated input: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read validated input: %w", err)
		}
		if _, ok := wanted[h.Name]; ok {
			if h.Typeflag != tar.TypeReg {
				return reject(CodeInputPathInvalid, "argument must reference a regular file")
			}
			wanted[h.Name] = true
		}
	}
	for p, found := range wanted {
		if !found {
			return reject(CodeInputPathInvalid, "input file %q does not exist", p)
		}
	}
	return nil
}
