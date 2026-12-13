//go:build !linux

package github

import "errors"

func requireMemoryFS(string) error {
	return errors.New("CP GitHub browser authorization requires Linux tmpfs")
}
