package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"

	"github.com/lorelum/agent-platform/internal/storage"
)

var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func inputPath(p, top string) bool {
	return !strings.ContainsAny(p, "\\\x00") && path.Clean(p) == p && strings.HasPrefix(p, top+"/") && p != top+"/"
}

func validateCallInput(c storage.ExecutionCall, tgz []byte) error {
	wanted := map[string]bool{}
	if !inputPath(c.PromptFile, "inputs") {
		return reject(CodeInputPathInvalid, "promptFile must reference a canonical inputs file")
	}
	wanted[c.PromptFile] = false
	if len(c.PiArgs)%2 != 0 {
		return reject(CodeInputInvalid, "piArgs must contain flag/value pairs")
	}
	for i := 0; i < len(c.PiArgs); i += 2 {
		flag, v := c.PiArgs[i], c.PiArgs[i+1]
		if strings.ContainsRune(v, 0) {
			return reject(CodeInputInvalid, "invalid piArgs value")
		}
		switch flag {
		case "--append-system-prompt", "--skill", "--extension":
			if !inputPath(v, "inputs") {
				return reject(CodeInputPathInvalid, "%s must reference an inputs file", flag)
			}
			wanted[v] = false
		case "--session":
			if strings.Contains(v, "/") {
				if !inputPath(v, "session") {
					return reject(CodeInputPathInvalid, "session file must be within session")
				}
				wanted[v] = false
			} else if !sessionIDPattern.MatchString(v) {
				return reject(CodeInputPathInvalid, "invalid session ID")
			}
		case "--thinking", "--tools":
			// Preserve native values (including extension tool patterns); do not maintain a second Pi parser.
		default:
			return reject(CodeInputInvalid, "piArgs flag %q is not allowed", flag)
		}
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
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA {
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

func wrapperArgs(c storage.ExecutionCall) []string {
	args := []string{"--prompt-file", "/" + c.PromptFile}
	for i := 0; i < len(c.PiArgs); i += 2 {
		flag, v := c.PiArgs[i], c.PiArgs[i+1]
		if flag == "--append-system-prompt" || flag == "--skill" || flag == "--extension" || flag == "--session" && strings.Contains(v, "/") {
			v = "/" + v
		}
		args = append(args, flag, v)
	}
	return args
}
