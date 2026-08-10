// Package manifest parses winget YAML package manifests (singleton or
// multi-file) into a logical per-version representation that maps 1:1 onto
// the winget REST API JSON schema.
package manifest

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Version is the merged, logical representation of a single package version,
// assembled from one or more winget YAML manifest files (version, installer,
// defaultLocale, locale — or a single singleton manifest).
type Version struct {
	PackageIdentifier string
	PackageVersion    string
	Channel           string
	DefaultLocale     map[string]any
	Locales           []map[string]any
	Installers        []map[string]any
}

// metaKeys are manifest bookkeeping fields that never appear in REST output
// objects directly.
var metaKeys = makeSet(
	"PackageIdentifier", "PackageVersion", "Channel",
	"ManifestType", "ManifestVersion", "DefaultLocale",
)

// localeKeys are the fields that belong to a locale object in the REST schema.
// Used to split a singleton manifest into locale vs. installer-default fields.
var localeKeys = makeSet(
	"PackageLocale", "Publisher", "PublisherUrl", "PublisherSupportUrl",
	"PrivacyUrl", "Author", "PackageName", "PackageUrl", "License",
	"LicenseUrl", "Copyright", "CopyrightUrl", "ShortDescription",
	"Description", "Tags", "ReleaseNotes", "ReleaseNotesUrl", "Moniker",
	"Agreements", "PurchaseUrl", "InstallationNotes", "Documentations", "Icons",
)

func makeSet(keys ...string) map[string]bool {
	s := make(map[string]bool, len(keys))
	for _, k := range keys {
		s[k] = true
	}
	return s
}

// ParseFiles builds a Version from the raw contents of the YAML files found
// in one version directory of a winget manifest repository.
func ParseFiles(files map[string][]byte) (*Version, error) {
	var (
		versionDoc    map[string]any
		installerDoc  map[string]any
		defLocaleDoc  map[string]any
		localeDocs    []map[string]any
		singletonDoc  map[string]any
	)

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml") {
			continue
		}
		var m map[string]any
		if err := yaml.Unmarshal(files[name], &m); err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		if m == nil {
			continue
		}
		normalizeMap(m)
		switch strings.ToLower(asString(m["ManifestType"])) {
		case "singleton":
			singletonDoc = m
		case "version":
			versionDoc = m
		case "installer":
			installerDoc = m
		case "defaultlocale":
			defLocaleDoc = m
		case "locale":
			localeDocs = append(localeDocs, m)
		default:
			// No/unknown ManifestType: guess from content.
			_, hasInstallers := m["Installers"]
			_, hasPublisher := m["Publisher"]
			switch {
			case hasInstallers && hasPublisher:
				singletonDoc = m
			case hasInstallers:
				installerDoc = m
			case hasPublisher:
				defLocaleDoc = m
			}
		}
	}

	v := &Version{DefaultLocale: map[string]any{}}

	if singletonDoc != nil {
		v.PackageIdentifier = asString(singletonDoc["PackageIdentifier"])
		v.PackageVersion = asString(singletonDoc["PackageVersion"])
		v.Channel = asString(singletonDoc["Channel"])
		defaults := map[string]any{}
		for k, val := range singletonDoc {
			switch {
			case metaKeys[k] || k == "Installers":
			case localeKeys[k]:
				v.DefaultLocale[k] = val
			default:
				defaults[k] = val
			}
		}
		if _, ok := v.DefaultLocale["PackageLocale"]; !ok {
			v.DefaultLocale["PackageLocale"] = "en-US"
		}
		v.Installers = mergeInstallers(singletonDoc["Installers"], defaults)
	} else {
		if installerDoc == nil {
			return nil, errors.New("no installer or singleton manifest found")
		}
		meta := installerDoc
		if versionDoc != nil {
			meta = versionDoc
		}
		v.PackageIdentifier = asString(meta["PackageIdentifier"])
		v.PackageVersion = asString(meta["PackageVersion"])
		v.Channel = asString(meta["Channel"])

		if defLocaleDoc != nil {
			for k, val := range defLocaleDoc {
				if !metaKeys[k] {
					v.DefaultLocale[k] = val
				}
			}
		}
		defaults := map[string]any{}
		for k, val := range installerDoc {
			if !metaKeys[k] && k != "Installers" {
				defaults[k] = val
			}
		}
		v.Installers = mergeInstallers(installerDoc["Installers"], defaults)

		for _, ld := range localeDocs {
			lm := map[string]any{}
			for k, val := range ld {
				if !metaKeys[k] {
					lm[k] = val
				}
			}
			v.Locales = append(v.Locales, lm)
		}
	}

	if v.PackageIdentifier == "" {
		return nil, errors.New("manifest missing PackageIdentifier")
	}
	if v.PackageVersion == "" {
		return nil, errors.New("manifest missing PackageVersion")
	}
	return v, nil
}

// mergeInstallers copies root-level installer defaults into each installer
// entry where the entry does not already define the key. This mirrors winget
// manifest semantics: the REST API has no root-level defaults, so they must
// be flattened into every installer.
func mergeInstallers(raw any, defaults map[string]any) []map[string]any {
	list, _ := raw.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		im, ok := item.(map[string]any)
		if !ok {
			continue
		}
		inst := make(map[string]any, len(im)+len(defaults))
		for k, val := range im {
			inst[k] = val
		}
		for k, dv := range defaults {
			if _, exists := inst[k]; !exists {
				inst[k] = dv
			}
		}
		out = append(out, inst)
	}
	return out
}

// RESTVersion returns the version object in winget REST API shape
// (VersionSchema + Locales + Installers). The returned maps share memory with
// the Version; callers that mutate them must clone first.
func (v *Version) RESTVersion() map[string]any {
	m := map[string]any{
		"PackageVersion": v.PackageVersion,
		"DefaultLocale":  v.DefaultLocale,
		"Installers":     v.Installers,
	}
	if v.Channel != "" {
		m["Channel"] = v.Channel
	}
	if len(v.Locales) > 0 {
		m["Locales"] = v.Locales
	}
	return m
}

func (v *Version) PackageName() string { return asString(v.DefaultLocale["PackageName"]) }
func (v *Version) Publisher() string   { return asString(v.DefaultLocale["Publisher"]) }
func (v *Version) Moniker() string     { return asString(v.DefaultLocale["Moniker"]) }

func (v *Version) Tags() []string { return asStrings(v.DefaultLocale["Tags"]) }

func (v *Version) Commands() []string {
	var out []string
	for _, inst := range v.Installers {
		out = appendUnique(out, asStrings(inst["Commands"])...)
	}
	return out
}

func (v *Version) PackageFamilyNames() []string {
	var out []string
	for _, inst := range v.Installers {
		if s := asString(inst["PackageFamilyName"]); s != "" {
			out = appendUnique(out, s)
		}
	}
	return out
}

func (v *Version) ProductCodes() []string {
	var out []string
	for _, inst := range v.Installers {
		if s := asString(inst["ProductCode"]); s != "" {
			out = appendUnique(out, s)
		}
		for _, e := range v.appsAndFeatures(inst) {
			if s := asString(e["ProductCode"]); s != "" {
				out = appendUnique(out, s)
			}
		}
	}
	return out
}

func (v *Version) UpgradeCodes() []string {
	var out []string
	for _, inst := range v.Installers {
		for _, e := range v.appsAndFeatures(inst) {
			if s := asString(e["UpgradeCode"]); s != "" {
				out = appendUnique(out, s)
			}
		}
	}
	return out
}

func (v *Version) AppsAndFeaturesEntryVersions() []string {
	var out []string
	for _, inst := range v.Installers {
		for _, e := range v.appsAndFeatures(inst) {
			if s := asString(e["DisplayVersion"]); s != "" {
				out = appendUnique(out, s)
			}
		}
	}
	return out
}

func (v *Version) InstallerTypes() []string {
	var out []string
	for _, inst := range v.Installers {
		if s := asString(inst["InstallerType"]); s != "" {
			out = appendUnique(out, s)
		}
		if s := asString(inst["NestedInstallerType"]); s != "" {
			out = appendUnique(out, s)
		}
	}
	return out
}

func (v *Version) appsAndFeatures(inst map[string]any) []map[string]any {
	list, _ := inst["AppsAndFeaturesEntries"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// CompareVersions compares two winget package version strings, returning
// -1, 0 or 1. Each dot-separated part is compared by its numeric prefix
// first, then by the case-insensitive remainder, matching winget's ordering
// closely enough for "latest version" selection.
func CompareVersions(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var sa, sb string
		if i < len(pa) {
			sa = strings.TrimSpace(pa[i])
		}
		if i < len(pb) {
			sb = strings.TrimSpace(pb[i])
		}
		na, ra := splitNumericPrefix(sa)
		nb, rb := splitNumericPrefix(sb)
		if na != nb {
			if na < nb {
				return -1
			}
			return 1
		}
		if c := strings.Compare(strings.ToLower(ra), strings.ToLower(rb)); c != 0 {
			return c
		}
	}
	return 0
}

func splitNumericPrefix(s string) (int64, string) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	n, err := strconv.ParseInt(s[:i], 10, 64)
	if err != nil {
		n = 0
	}
	return n, s[i:]
}

// normalizeMap fixes up YAML-decoded values for JSON output: yaml.v3 decodes
// bare dates (e.g. ReleaseDate: 2024-01-15) into time.Time, which would
// marshal as a full RFC3339 timestamp instead of the date string winget
// expects.
func normalizeMap(m map[string]any) {
	for k, val := range m {
		m[k] = normalizeValue(val)
	}
}

func normalizeValue(v any) any {
	switch t := v.(type) {
	case time.Time:
		if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 {
			return t.Format("2006-01-02")
		}
		return t.Format(time.RFC3339)
	case map[string]any:
		normalizeMap(t)
		return t
	case []any:
		for i := range t {
			t[i] = normalizeValue(t[i])
		}
		return t
	default:
		return v
	}
}

func asString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case uint64:
		return strconv.FormatUint(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	default:
		return ""
	}
}

func asStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s := asString(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func appendUnique(dst []string, values ...string) []string {
	for _, v := range values {
		found := false
		for _, existing := range dst {
			if strings.EqualFold(existing, v) {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, v)
		}
	}
	return dst
}
