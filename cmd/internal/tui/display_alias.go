package tui

import "strings"

// Names affect presentation only. Keep the original endpoint ID (including
// its revision) for model selection, requests and usage attribution.
func modelDisplayID(id string) string {
	for _, prefix := range []string{"accounts/fireworks/models/", "deepseek-ai/", "deepseek/"} {
		if rest, ok := strings.CutPrefix(id, prefix); ok && rest != "" && !strings.Contains(rest, "/") {
			id = rest
			break
		}
	}
	if strings.HasPrefix(id, "deepseek-v4p1-") || id == "deepseek-v4p1" {
		id = strings.Replace(id, "deepseek-v4p1", "deepseek-v4.1", 1)
	}
	return id
}

// Use the family spelling for compact Opus version labels in the header
// and cards. The saved alias and the provider's model ID are unchanged.
func displayModelAlias(name string) string {
	if version, ok := strings.CutPrefix(name, "opus"); ok && version != "" && strings.Trim(version, "0123456789.") == "" && version[0] >= '0' && version[0] <= '9' {
		return "Opus" + version
	}
	return name
}

func modelAlias(names map[string]string, id string) string {
	if len(names) == 0 {
		return ""
	}
	key := modelDisplayID(id)
	if v := names[key]; v != "" {
		return v
	}
	if v := names[id]; v != "" {
		return v
	}
	// Old display.json files can contain a provider-qualified ID only.
	// Preserve conflicting values on disk until the user saves a new name.
	var value string
	for k, v := range names {
		if modelDisplayID(k) == key {
			if value != "" && value != v {
				return ""
			}
			value = v
		}
	}
	return value
}
