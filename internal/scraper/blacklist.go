package scraper

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"wingetmirror/internal/manifest"
)

// Blacklist is the on-disk blocklist configuration (YAML). A package is
// blocked when ANY rule matches. See blacklist.example.yaml.
type Blacklist struct {
	// BlockedScripts are Unicode script names (per Go's unicode.Scripts,
	// e.g. "Han", "Cyrillic"). A package is blocked when its
	// PackageIdentifier — or the default locale's PackageName, Publisher or
	// Moniker — contains any character from one of these scripts. Only the
	// DEFAULT locale is checked: western packages routinely ship translated
	// zh-CN/ru-RU locale files, and those must not trigger a block.
	BlockedScripts []string `yaml:"blockedScripts"`
	// Packages are exact PackageIdentifiers, case-insensitive.
	Packages []string `yaml:"packages"`
	// Publishers match the first segment of the PackageIdentifier (spaces
	// ignored, case-insensitive) or appear as consecutive whole words in the
	// manifest's Publisher field — so "Epic Games" matches publisher
	// "Epic Games, Inc." but "EA" never matches "TEAm".
	Publishers []string `yaml:"publishers"`
	// Patterns are case-insensitive regular expressions matched against the
	// PackageIdentifier.
	Patterns []string `yaml:"patterns"`

	scripts []*unicode.RangeTable
	pkgSet  map[string]bool
	pubSet  map[string]bool // lowercase, spaces stripped
	regexps []*regexp.Regexp
}

// LoadBlacklist reads and compiles a blacklist YAML file.
func LoadBlacklist(path string) (*Blacklist, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b Blacklist
	if err := yaml.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	for _, name := range b.BlockedScripts {
		tbl, ok := unicode.Scripts[name]
		if !ok {
			return nil, fmt.Errorf("%s: unknown Unicode script %q (examples: Han, Cyrillic, Arabic, Hangul)", path, name)
		}
		b.scripts = append(b.scripts, tbl)
	}
	b.pkgSet = map[string]bool{}
	for _, p := range b.Packages {
		b.pkgSet[strings.ToLower(strings.TrimSpace(p))] = true
	}
	b.pubSet = map[string]bool{}
	for _, p := range b.Publishers {
		b.pubSet[normalizePublisherKey(p)] = true
	}
	for _, p := range b.Patterns {
		re, err := regexp.Compile("(?i)" + p)
		if err != nil {
			return nil, fmt.Errorf("%s: pattern %q: %w", path, p, err)
		}
		b.regexps = append(b.regexps, re)
	}
	return &b, nil
}

// RuleCount returns how many rules are active, for logging.
func (b *Blacklist) RuleCount() int {
	if b == nil {
		return 0
	}
	return len(b.scripts) + len(b.pkgSet) + len(b.pubSet) + len(b.regexps)
}

// BlockReasonID evaluates the rules that need only the PackageIdentifier.
// Used to pre-filter package lists before any network traffic.
func (b *Blacklist) BlockReasonID(pkgID string) (string, bool) {
	if b == nil {
		return "", false
	}
	if b.pkgSet[strings.ToLower(pkgID)] {
		return "package identifier is listed", true
	}
	if seg, _, _ := strings.Cut(pkgID, "."); b.pubSet[normalizePublisherKey(seg)] {
		return fmt.Sprintf("publisher %q is listed", seg), true
	}
	for i, re := range b.regexps {
		if re.MatchString(pkgID) {
			return fmt.Sprintf("identifier matches pattern %q", b.Patterns[i]), true
		}
	}
	if s := b.blockedScriptIn(pkgID); s != "" {
		return fmt.Sprintf("identifier contains %s characters", s), true
	}
	return "", false
}

// BlockReason evaluates all rules against a parsed manifest, including the
// default locale's PackageName/Publisher/Moniker.
func (b *Blacklist) BlockReason(mv *manifest.Version) (string, bool) {
	if b == nil {
		return "", false
	}
	if reason, blocked := b.BlockReasonID(mv.PackageIdentifier); blocked {
		return reason, true
	}
	publisher := mv.Publisher()
	for _, entry := range b.Publishers {
		if wordSeqMatch(publisher, entry) {
			return fmt.Sprintf("publisher %q is listed", publisher), true
		}
	}
	for _, field := range []struct{ name, value string }{
		{"PackageName", mv.PackageName()},
		{"Publisher", publisher},
		{"Moniker", mv.Moniker()},
	} {
		if s := b.blockedScriptIn(field.value); s != "" {
			return fmt.Sprintf("%s contains %s characters", field.name, s), true
		}
	}
	return "", false
}

func (b *Blacklist) blockedScriptIn(s string) string {
	for _, r := range s {
		for i, tbl := range b.scripts {
			if unicode.Is(tbl, r) {
				return b.BlockedScripts[i]
			}
		}
	}
	return ""
}

func normalizePublisherKey(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

// wordSeqMatch reports whether entry's words appear as a consecutive word
// sequence in text (case-insensitive, punctuation ignored) — matching
// "Valve" in "Valve Corporation" without letting "EA" match "TEAm".
func wordSeqMatch(text, entry string) bool {
	tw := splitWords(text)
	ew := splitWords(entry)
	if len(ew) == 0 || len(tw) < len(ew) {
		return false
	}
	for i := 0; i+len(ew) <= len(tw); i++ {
		match := true
		for j := range ew {
			if tw[i+j] != ew[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func splitWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}
