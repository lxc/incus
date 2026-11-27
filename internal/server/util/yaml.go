package util

import (
	"errors"

	"gopkg.in/yaml.v3"
)

// YAMLCheckNoAliases refuses YAML data using aliases, as those get expanded in full when the data is decoded.
func YAMLCheckNoAliases(data []byte) error {
	var doc yaml.Node

	// Aliases aren't expanded when loading into a node tree.
	err := yaml.Unmarshal(data, &doc)
	if err != nil {
		return err
	}

	if yamlHasAlias(&doc) {
		return errors.New("YAML aliases aren't allowed")
	}

	return nil
}

// yamlHasAlias returns whether the node tree holds an alias.
func yamlHasAlias(node *yaml.Node) bool {
	if node.Kind == yaml.AliasNode {
		return true
	}

	for _, child := range node.Content {
		if yamlHasAlias(child) {
			return true
		}
	}

	return false
}
