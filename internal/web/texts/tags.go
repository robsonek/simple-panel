package texts

import (
	"slices"
	"strings"
)

// UsualTag brings together the tags that a language has: browsers name a country where the script is what counts, and some
// languages had another tag before. A directory has the usual one, or no browser would get what is in it.
func UsualTag(tag string) string {
	parts := strings.Split(strings.ReplaceAll(tag, "_", "-"), "-")
	parts[0] = strings.ToLower(parts[0])
	has := func(any ...string) bool {
		return slices.ContainsFunc(parts[1:], func(part string) bool { return slices.Contains(any, strings.ToLower(part)) })
	}
	switch parts[0] {
	case "zh":
		if has("hant") || has("tw", "hk", "mo") && !has("hans") {
			return "zh-Hant"
		}
		return "zh-Hans"
	case "sr":
		if has("latn") || has("me") && !has("cyrl") {
			return "sr-Latn"
		}
		return "sr-Cyrl"
	case "no":
		parts[0] = "nb"
	case "iw":
		parts[0] = "he"
	case "in":
		parts[0] = "id"
	}
	for i, part := range parts[1:] {
		if len(part) == 2 { // a country
			parts[i+1] = strings.ToUpper(part)
		}
	}
	return strings.Join(parts, "-")
}
