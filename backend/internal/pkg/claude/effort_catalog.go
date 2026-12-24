package claude

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	effortLowMediumHigh         = []string{"low", "medium", "high"}
	effortLowMediumHighMax      = []string{"low", "medium", "high", "max"}
	effortLowMediumHighXHighMax = []string{"low", "medium", "high", "xhigh", "max"}
)

var effortFamilies = []struct {
	family string
	levels []string
}{
	{family: "claude-mythos-preview", levels: effortLowMediumHighMax},
	{family: "claude-mythos-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-fable-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-sonnet-4-6", levels: effortLowMediumHighMax},
	{family: "claude-sonnet-5-6", levels: effortLowMediumHighXHighMax},
	{family: "claude-sonnet-5-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-sonnet-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-opus-4-8", levels: effortLowMediumHighXHighMax},
	{family: "claude-opus-4-7", levels: effortLowMediumHighXHighMax},
	{family: "claude-opus-4-6", levels: effortLowMediumHighMax},
	{family: "claude-opus-4-5", levels: effortLowMediumHigh},
	{family: "claude-opus-5-6", levels: effortLowMediumHighXHighMax},
	{family: "claude-opus-5-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-opus-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-haiku-5-5", levels: effortLowMediumHighXHighMax},
}

// EffortLevelsForModel returns the output_config.effort values accepted by a
// Claude model, ordered from the lightest to the deepest reasoning level.
func EffortLevelsForModel(model string) []string {
	id := normalizeEffortModelID(model)
	for _, entry := range effortFamilies {
		if id == entry.family || strings.HasPrefix(id, entry.family+"-") {
			return append([]string(nil), entry.levels...)
		}
	}
	return nil
}

// Claude56ModelID returns the exact 5.6 catalog ID, or an empty string for other models.
func Claude56ModelID(model string) string {
	id := normalizeEffortModelID(model)
	switch id {
	case "claude-opus-5-6", "claude-sonnet-5-6":
		return id
	}
	return ""
}

// PreservesThinkingSignatures identifies models whose signed thinking history
// must survive request filtering and protocol conversion.
func PreservesThinkingSignatures(model string) bool {
	switch normalizeEffortModelID(model) {
	case "claude-opus-5-6", "claude-sonnet-5-6", "claude-opus-5-5", "claude-sonnet-5-5",
		"claude-haiku-5-5", "claude-fable-5-2", "claude-mythos-5-2":
		return true
	}
	return false
}

// IsOpus55 identifies the fixed Opus 5.5 ID after provider/local suffix normalization.
func IsOpus55(model string) bool {
	return normalizeEffortModelID(model) == "claude-opus-5-5"
}

// IsSonnet55 identifies the fixed Sonnet 5.5 ID after provider/local suffix normalization.
func IsSonnet55(model string) bool {
	return normalizeEffortModelID(model) == "claude-sonnet-5-5"
}

// IsHaiku55 identifies the fixed Haiku 5.5 ID after provider/local suffix normalization.
func IsHaiku55(model string) bool {
	return normalizeEffortModelID(model) == "claude-haiku-5-5"
}

// FORK: RequiresAdaptiveThinking / adaptiveVersionRe 为本地新增（上游以 IsFable52/IsMythos52 代替）。
var adaptiveVersionRe = regexp.MustCompile(`claude-(haiku|sonnet|opus)-(\d+)(?:[-.](\d+))?`)

// RequiresAdaptiveThinking reports whether a Claude model rejects the legacy
// thinking.type="enabled" + budget_tokens form and only accepts
// thinking.type="adaptive" (depth controlled by output_config.effort).
//
// Known adaptive-only families:
//   - Fable 5 (always-on adaptive thinking)
//   - Opus 4.7 and newer
//   - Sonnet 5 and newer
//
// Older models (Opus 4.6, Sonnet 4.6, Haiku 4.5, ...) still accept "enabled".
// Opus/Sonnet/Haiku 5.5 have dedicated handling in validateClaude55Request.
func RequiresAdaptiveThinking(model string) bool {
	id := normalizeEffortModelID(model)
	if strings.HasPrefix(id, "claude-fable-5") {
		return true
	}
	match := adaptiveVersionRe.FindStringSubmatch(id)
	if match == nil {
		return false
	}
	major, err := strconv.Atoi(match[2])
	if err != nil {
		return false
	}
	minor := 0
	if match[3] != "" {
		minor, _ = strconv.Atoi(match[3])
	}
	switch match[1] {
	case "opus":
		return major > 4 || (major == 4 && minor >= 7)
	case "sonnet":
		return major >= 5
	default:
		return false
	}
}

// IsFable52 identifies Fable 5.2 after provider/local suffix normalization.
func IsFable52(model string) bool {
	return normalizeEffortModelID(model) == "claude-fable-5-2"
}

// IsMythos52 identifies Mythos 5.2 after provider/local suffix normalization.
func IsMythos52(model string) bool {
	return normalizeEffortModelID(model) == "claude-mythos-5-2"
}

func normalizeEffortModelID(model string) string {
	id := strings.ToLower(strings.TrimSpace(model))
	id = strings.TrimPrefix(id, "models/")
	if slash := strings.IndexByte(id, '/'); slash >= 0 {
		id = strings.TrimPrefix(strings.TrimSpace(id[slash+1:]), "models/")
	}
	for _, prefix := range []string{"us.", "eu.", "apac.", "jp.", "au.", "us-gov.", "global."} {
		id = strings.TrimPrefix(id, prefix)
	}
	id = strings.TrimPrefix(id, "anthropic.")
	id = strings.TrimSuffix(id, "-thinking")
	// OpenRouter uses dotted minor versions for some models. Normalize them
	// before effort, thinking, and billing family lookups.
	if id == "claude-opus-5.6" {
		id = "claude-opus-5-6"
	}
	if id == "claude-opus-5.5" {
		id = "claude-opus-5-5"
	}
	if id == "claude-sonnet-5.6" {
		id = "claude-sonnet-5-6"
	}
	if id == "claude-sonnet-5.5" {
		id = "claude-sonnet-5-5"
	}
	if id == "claude-haiku-5.5" {
		id = "claude-haiku-5-5"
	}
	if mapped, ok := ModelIDReverseOverrides[id]; ok {
		id = mapped
	}
	if len(id) >= 9 {
		suffix := id[len(id)-9:]
		if suffix[0] == '-' || suffix[0] == '@' {
			digits := true
			for _, r := range suffix[1:] {
				if !unicode.IsDigit(r) {
					digits = false
					break
				}
			}
			if digits {
				id = id[:len(id)-9]
			}
		}
	}
	return id
}

// SupportsMidConversationSystem returns true for Claude models that support
// inline system messages (Claude 5.x and later). Earlier models (3.x, 4.x)
// require system content to be hoisted to the top-level system parameter.
// See: https://docs.anthropic.com/en/docs/build-with-claude/extended-thinking#mid-conversation-system-messages
func SupportsMidConversationSystem(model string) bool {
	normalized := normalizeEffortModelID(model)
	if !strings.HasPrefix(normalized, "claude-") {
		return false
	}
	// Extract major version from claude-{family}-{major}-{minor} or claude-{family}-{major}
	// e.g., "claude-opus-5-5" -> parts[2] = "5"
	//       "claude-sonnet-5" -> parts[2] = "5"
	parts := strings.Split(normalized, "-")
	if len(parts) < 3 {
		return false
	}
	// parts[0]="claude", parts[1]="opus/sonnet/haiku/etc", parts[2]=major version
	majorStr := parts[2]
	// Handle potential decimal point (though normalizeEffortModelID already handles it)
	if dotIdx := strings.IndexByte(majorStr, '.'); dotIdx >= 0 {
		majorStr = majorStr[:dotIdx]
	}
	// Parse major version number
	major := 0
	for _, r := range majorStr {
		if !unicode.IsDigit(r) {
			return false
		}
		major = major*10 + int(r-'0')
	}
	// Claude 5.x and later support inline system messages
	return major >= 5
}
