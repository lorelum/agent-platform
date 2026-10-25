package omp

import (
	"fmt"
	"strings"

	"go.yaml.in/yaml/v3"
)

func validateProviders(root *yaml.Node) error {
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "providers" {
			continue
		}
		mapping := root.Content[i+1]
		if mapping.Kind != yaml.MappingNode {
			return fmt.Errorf("%w: providers must be a mapping", ErrInvalid)
		}
		for j := 0; j+1 < len(mapping.Content); j += 2 {
			if strings.TrimSpace(mapping.Content[j].Value) == "" {
				return fmt.Errorf("%w: provider key must not be empty", ErrInvalid)
			}
			entry := mapping.Content[j+1]
			if entry.Kind != yaml.MappingNode {
				return fmt.Errorf("%w: provider entries must be mappings", ErrInvalid)
			}
			for k := 0; k+1 < len(entry.Content); k += 2 {
				if entry.Content[k].Value == "headers" && entry.Content[k+1].Kind != yaml.MappingNode {
					return fmt.Errorf("%w: provider headers must be a mapping", ErrInvalid)
				}
			}
		}
	}
	return nil
}
