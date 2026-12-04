package config

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
)

type configYAMLError struct{ error }

func (c *Config) UnmarshalYAML(node *yaml.Node) (err error) {
	defer func() {
		if err != nil {
			err = &configYAMLError{err}
		}
	}()
	if err := checkYAMLNodes(node, false); err != nil {
		return err
	}
	fields, err := yamlFields(node)
	if err != nil {
		return err
	}
	for _, mode := range fields["mode"] {
		if mode = unwrapYAML(mode); mode == nil || mode.Tag != "!!str" && mode.Tag != "!!null" {
			return errors.New("mode must be a string or null")
		}
	}
	multi := configHasAgents(node)
	if multi {
		if err := checkYAMLNodes(node, true); err != nil {
			return err
		}
		for _, name := range []string{"aily", "auth_token", "shared_secret", "headers", "jwt", "default", "groups", "session_name_claim", "session_name_prefix", "role_bindings", "session_defaults", "default_role", "agents", "role_arn"} {
			if len(fields[name]) != 0 {
				return errors.New("identity.agents cannot use legacy or misplaced root identity fields")
			}
		}
		for _, identity := range fields["identity"] {
			if err := checkAgentIdentityYAML(identity); err != nil {
				return err
			}
		}
	} else {
		for _, section := range []string{"identity", "aily"} {
			for _, identity := range fields[section] {
				identityFields, err := yamlFields(identity)
				if err == nil && len(identityFields["default_role"]) != 0 {
					return errors.New("identity.default_role requires identity.agents")
				}
			}
		}
	}
	type plain Config
	value := plain(*c)
	if err := node.Decode(&value); err != nil {
		return errors.New("invalid server configuration YAML")
	}
	if multi && !value.Identity.MultiAgent() {
		return errors.New("identity.agents must not be hidden by a YAML merge override")
	}
	*c = Config(value)
	return nil
}

func configHasAgents(node *yaml.Node) bool {
	fields, err := yamlFields(node)
	if err != nil {
		return false
	}
	for _, section := range []string{"identity", "aily"} {
		for _, identity := range fields[section] {
			identityFields, err := yamlFields(identity)
			if err == nil && len(identityFields["agents"]) != 0 {
				return true
			}
		}
	}
	return false
}

func checkAgentIdentityYAML(node *yaml.Node) error {
	fields, err := agentYAMLFields(node, "identity", map[string]string{
		"enabled": "!!bool", "require_identity": "!!bool", "namespace": "!!str",
		"max_tenants": "!!int", "default_role": "!!map", "agents": "!!map",
	})
	if err != nil {
		return err
	}
	for _, role := range fields["default_role"] {
		if _, err := agentYAMLFields(role, "identity.default_role", map[string]string{"role_arn": "!!str"}); err != nil {
			return err
		}
	}
	for _, agents := range fields["agents"] {
		profiles, err := yamlFields(agents)
		if err != nil || len(profiles) == 0 {
			return errors.New("identity.agents must contain at least one agent")
		}
		for id, nodes := range profiles {
			if !ValidNamespace(id) {
				return errors.New("invalid identity.agents ID")
			}
			for _, profile := range nodes {
				if err := checkAgentYAML(profile); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func checkAgentYAML(node *yaml.Node) error {
	fields, err := agentYAMLFields(node, "identity.agents profile", map[string]string{
		"auth_token": "!!str", "auth_token_env": "!!str", "token_format": "!!str",
		"headers": "!!map", "jwt": "!!map", "session_name_claim": "!!str", "session_name_prefix": "!!str",
	})
	if err != nil {
		return err
	}
	if (len(fields["auth_token"]) == 0) == (len(fields["auth_token_env"]) == 0) {
		return errors.New("identity.agents requires exactly one of auth_token and auth_token_env")
	}
	for _, env := range fields["auth_token_env"] {
		if !validAgentEnvironment(unwrapYAML(env).Value, "_TOKEN") {
			return errors.New("invalid identity.agents.auth_token_env reference")
		}
	}
	for _, headers := range fields["headers"] {
		if _, err := agentYAMLFields(headers, "identity.agents.headers", map[string]string{"token": "!!str", "user": "!!str", "email": "!!str"}); err != nil {
			return err
		}
	}
	for _, jwt := range fields["jwt"] {
		fields, err := agentYAMLFields(jwt, "identity.agents.jwt", map[string]string{
			"enabled": "!!bool", "secret": "!!str", "secret_env": "!!str", "secrets": "!!seq",
			"header": "!!str", "token_format": "!!str", "required_claims": "!!map",
		})
		if err != nil {
			return err
		}
		if len(fields["secret"]) != 0 && len(fields["secret_env"]) != 0 {
			return errors.New("identity.agents.jwt.secret and secret_env are mutually exclusive")
		}
		for _, env := range fields["secret_env"] {
			if !validAgentEnvironment(unwrapYAML(env).Value, "_SECRET") {
				return errors.New("invalid identity.agents.jwt.secret_env reference")
			}
		}
		for _, secrets := range fields["secrets"] {
			for _, secret := range unwrapYAML(secrets).Content {
				if secret = unwrapYAML(secret); secret == nil || secret.Tag != "!!str" {
					return errors.New("identity.agents.jwt.secrets requires strings")
				}
			}
		}
		for _, claims := range fields["required_claims"] {
			if _, err := agentYAMLFields(claims, "identity.agents.jwt.required_claims", map[string]string{"tenant_id": "!!str", "agent_id": "!!str"}); err != nil {
				return err
			}
		}
	}
	return nil
}

func agentYAMLFields(node *yaml.Node, path string, allowed map[string]string) (map[string][]*yaml.Node, error) {
	fields, err := yamlFields(node)
	if err != nil {
		return nil, fmt.Errorf("%s requires a mapping", path)
	}
	for name, nodes := range fields {
		tag, ok := allowed[name]
		if !ok {
			return nil, fmt.Errorf("%s contains an unsupported or legacy field", path)
		}
		for _, node := range nodes {
			if node = unwrapYAML(node); node == nil || node.Tag != tag {
				return nil, fmt.Errorf("invalid %s.%s type", path, name)
			}
		}
	}
	return fields, nil
}

func unwrapYAML(node *yaml.Node) *yaml.Node {
	seen := map[*yaml.Node]bool{}
	for node != nil && node.Kind == yaml.AliasNode {
		if seen[node] {
			return nil
		}
		seen[node] = true
		node = node.Alias
	}
	return node
}

func yamlFields(node *yaml.Node) (map[string][]*yaml.Node, error) {
	fields := map[string][]*yaml.Node{}
	seen := map[*yaml.Node]bool{}
	var collect func(*yaml.Node) error
	collect = func(node *yaml.Node) error {
		node = unwrapYAML(node)
		if node == nil || node.Kind != yaml.MappingNode {
			return errors.New("invalid configuration mapping")
		}
		if seen[node] {
			return nil
		}
		seen[node] = true
		for n := 0; n+1 < len(node.Content); n += 2 {
			key := unwrapYAML(node.Content[n])
			if key == nil || key.Kind != yaml.ScalarNode {
				return errors.New("invalid configuration key")
			}
			value := node.Content[n+1]
			if key.Tag == "!!merge" {
				merged := unwrapYAML(value)
				if merged != nil && merged.Kind == yaml.SequenceNode {
					for _, child := range merged.Content {
						if err := collect(child); err != nil {
							return err
						}
					}
				} else if err := collect(merged); err != nil {
					return err
				}
			} else {
				fields[key.Value] = append(fields[key.Value], value)
			}
		}
		return nil
	}
	return fields, collect(node)
}

func checkYAMLNodes(root *yaml.Node, strictKeys bool) error {
	visiting, done := map[*yaml.Node]bool{}, map[*yaml.Node]bool{}
	var walk func(*yaml.Node) error
	walk = func(node *yaml.Node) error {
		if node == nil || visiting[node] {
			return errors.New("invalid cyclic configuration YAML")
		}
		if done[node] {
			return nil
		}
		visiting[node] = true
		if node.Kind == yaml.AliasNode {
			if err := walk(node.Alias); err != nil {
				return err
			}
		}
		if node.Kind == yaml.MappingNode {
			keys := map[string]bool{}
			for n := 0; n+1 < len(node.Content); n += 2 {
				key := unwrapYAML(node.Content[n])
				if key == nil || key.Kind != yaml.ScalarNode || strictKeys && key.Tag != "!!str" && key.Tag != "!!merge" {
					return errors.New("invalid configuration YAML key")
				}
				if keys[key.Value] {
					return errors.New("duplicate configuration YAML key")
				}
				keys[key.Value] = true
			}
		}
		for _, child := range node.Content {
			if err := walk(child); err != nil {
				return err
			}
		}
		delete(visiting, node)
		done[node] = true
		return nil
	}
	return walk(root)
}
