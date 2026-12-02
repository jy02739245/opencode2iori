package gateway

import (
	"strings"

	wire "opencode2api/internal/protocol"
)

type toolAdapterSpec struct {
	official     string
	fields       map[string]string // official field -> client field
	wireFields   []string
	clientSchema map[string]any
}

var clientToolAdapters = map[string]toolAdapterSpec{
	"read":  {official: "read", fields: map[string]string{"path": "file_path"}},
	"edit":  {official: "edit", fields: map[string]string{"path": "file_path", "oldString": "old_string", "newString": "new_string", "replaceAll": "replace_all"}},
	"skill": {official: "skill", fields: map[string]string{"id": "name"}},
	"write": {official: "write", fields: map[string]string{"path": "file_path"}},
}

func clientAdapterName(name string) (toolAdapterSpec, bool) {
	spec, ok := clientToolAdapters[strings.ToLower(name)]
	return spec, ok
}

// capabilityAlias maps a client tool that has no official name to the official
// tool that does the same job on each lane. fields renames official argument
// names to the client's spelling. The model only sees the official definition,
// so its calls must map back to the client tool and to that tool's argument
// names; otherwise the model's natural choice (the official name) would be a
// call the client cannot execute.
type capabilityAlias struct {
	v1, v2 string
	fields map[string]string // official field -> client field
}

var capabilityAliases = map[string]capabilityAlias{
	"exec_command": {v1: "bash", v2: "shell"},
	// Hermes names its shell tool "terminal"; binding it lets the model's
	// official shell calls reach the client and hides official file tools the
	// client cannot run (see hiddenOfficialTools).
	"terminal": {v1: "bash", v2: "shell"},
	// Hermes file tools use the official argument names but not the official
	// tool names, so they need the same binding to stay executable.
	"read_file":  {v1: "read", v2: "read"},
	"write_file": {v1: "write", v2: "write"},
	"patch": {
		v1: "edit", v2: "edit",
		fields: map[string]string{"oldString": "old_string", "newString": "new_string", "replaceAll": "replace_all"},
	},
	// The 1.x lane has no execute tool.
	"execute_code": {v2: "execute"},
	"skill_view":   {v1: "skill", v2: "skill", fields: map[string]string{"id": "name"}},
	// Hermes's search_files covers content search; file search stays on the
	// client tool because the official glob contract selects no target.
	"search_files": {v1: "grep", v2: "grep", fields: map[string]string{"include": "file_glob"}},
}

// capabilityToolDefinition returns the official contract a client tool takes
// over, with the argument fields that differ between the two contracts. It
// reports false when the client tool has no official counterpart on this lane.
func capabilityToolDefinition(entry map[string]any, protocol wire.Protocol, v1 bool) (string, toolAdapterSpec, bool) {
	parameters, name, ok := toolSchema(entry, protocol)
	if !ok {
		return "", toolAdapterSpec{}, false
	}
	alias, exists := capabilityAliases[strings.ToLower(name)]
	if !exists {
		return "", toolAdapterSpec{}, false
	}
	official := alias.v2
	if v1 {
		official = alias.v1
	}
	definition, exists := officialToolDefinition(official, v1)
	if !exists {
		return "", toolAdapterSpec{}, false
	}
	spec := toolAdapterSpec{official: official, fields: map[string]string{}, clientSchema: parameters}
	officialProps, _ := definition.Parameters["properties"].(map[string]any)
	for field := range officialProps {
		spec.wireFields = append(spec.wireFields, field)
	}
	clientProps, _ := parameters["properties"].(map[string]any)
	for field, clientField := range alias.fields {
		if _, exists := clientProps[clientField]; exists {
			spec.fields[field] = clientField
		}
	}
	// The official shell passes the command as "command"; a client that names
	// the same argument "cmd" (codex's exec_command) needs the rename.
	if _, hasCmd := clientProps["cmd"]; hasCmd {
		if _, hasCommand := clientProps["command"]; !hasCommand {
			spec.fields["command"] = "cmd"
		}
	}
	// Hermes's terminal timeout is in seconds while the official shell's is in
	// milliseconds. Drop it so the client default applies instead of waiting
	// 1000x longer than the model asked.
	if strings.EqualFold(name, "terminal") {
		kept := make(map[string]any, len(clientProps))
		for field, schema := range clientProps {
			if field != "timeout" {
				kept[field] = schema
			}
		}
		spec.clientSchema = map[string]any{"type": "object", "properties": kept, "additionalProperties": false}
	}
	return name, spec, true
}

func toolSchema(entry map[string]any, protocol wire.Protocol) (map[string]any, string, bool) {
	var function map[string]any
	switch protocol {
	case wire.Chat:
		function, _ = entry["function"].(map[string]any)
		if function == nil {
			return nil, "", false
		}
		parameters, _ := function["parameters"].(map[string]any)
		name, _ := function["name"].(string)
		return parameters, name, name != ""
	case wire.Responses:
		parameters, _ := entry["parameters"].(map[string]any)
		name, _ := entry["name"].(string)
		return parameters, name, name != ""
	case wire.Anthropic:
		parameters, _ := entry["input_schema"].(map[string]any)
		name, _ := entry["name"].(string)
		return parameters, name, name != ""
	default:
		return nil, "", false
	}
}

func adaptToolDefinition(entry map[string]any, protocol wire.Protocol, v1 bool) (string, toolAdapterSpec, bool) {
	parameters, name, ok := toolSchema(entry, protocol)
	if !ok {
		return "", toolAdapterSpec{}, false
	}
	official := strings.ToLower(name)
	definition, exists := officialToolDefinition(official, v1)
	if !exists {
		return name, toolAdapterSpec{}, false
	}
	spec := toolAdapterSpec{official: official, fields: map[string]string{}, clientSchema: parameters}
	clientProps, _ := parameters["properties"].(map[string]any)
	required := map[string]bool{}
	if fields, ok := parameters["required"].([]any); ok {
		for _, field := range fields {
			if name, ok := field.(string); ok {
				required[name] = true
			}
		}
	}
	officialProps, _ := definition.Parameters["properties"].(map[string]any)
	aliases, _ := clientAdapterName(name)
	for field := range officialProps {
		spec.wireFields = append(spec.wireFields, field)
		aliasField := field
		if v1 && field == "filePath" {
			aliasField = "path"
		}
		target := aliases.fields[aliasField]
		_, hasTarget := clientProps[target]
		_, hasCanonical := clientProps[field]
		// Prefer the required client alias over an optional canonical spelling.
		if hasTarget && (!hasCanonical || required[target] && !required[field]) {
			spec.fields[field] = target
		}
	}
	return name, spec, true
}
