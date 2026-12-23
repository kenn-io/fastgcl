package gocritic

import (
	"strings"

	"github.com/golangci/golangci-lint/v2/pkg/config"
)

// hasRuleFiles reports whether the ruleguard check has rules of the user.
func hasRuleFiles(settings *config.GoCriticSettings) bool {
	for check, params := range settings.SettingsPerCheck {
		if !strings.EqualFold(check, "ruleguard") {
			continue
		}
		for name, value := range params {
			if s, ok := value.(string); strings.EqualFold(name, "rules") && (!ok || s != "") {
				return true
			}
		}
	}
	return false
}
