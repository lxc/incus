package util

import (
	"go.yaml.in/yaml/v4"
	"go.yaml.in/yaml/v4/plugin/loaderlimits"
)

// YAMLNoAliases is a YAML loader option which refuses aliases, as those get expanded in full when the data is encoded again.
var YAMLNoAliases = yaml.WithPlugin(loaderlimits.New(loaderlimits.AliasValue(0)))
