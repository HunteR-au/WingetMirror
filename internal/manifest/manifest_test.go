package manifest

import "testing"

const versionYAML = `
PackageIdentifier: Test.App
PackageVersion: 1.2.3
DefaultLocale: en-US
ManifestType: version
ManifestVersion: 1.6.0
`

const installerYAML = `
PackageIdentifier: Test.App
PackageVersion: 1.2.3
InstallerType: zip
NestedInstallerType: portable
Commands:
- testapp
Installers:
- Architecture: x64
  InstallerUrl: https://example.com/a-x64.zip
  InstallerSha256: AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
- Architecture: x86
  InstallerType: msi
  InstallerUrl: https://example.com/a-x86.msi
  InstallerSha256: BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB
  ProductCode: '{ABC-123}'
ManifestType: installer
ManifestVersion: 1.6.0
`

const localeYAML = `
PackageIdentifier: Test.App
PackageVersion: 1.2.3
PackageLocale: en-US
Publisher: Test Corp
PackageName: Test App
License: MIT
ShortDescription: A test app
Moniker: testapp
Tags:
- testing
ManifestType: defaultLocale
ManifestVersion: 1.6.0
`

func TestParseMultiFile(t *testing.T) {
	v, err := ParseFiles(map[string][]byte{
		"Test.App.yaml":              []byte(versionYAML),
		"Test.App.installer.yaml":    []byte(installerYAML),
		"Test.App.locale.en-US.yaml": []byte(localeYAML),
	})
	if err != nil {
		t.Fatal(err)
	}
	if v.PackageIdentifier != "Test.App" || v.PackageVersion != "1.2.3" {
		t.Fatalf("bad identity: %q %q", v.PackageIdentifier, v.PackageVersion)
	}
	if v.PackageName() != "Test App" || v.Publisher() != "Test Corp" || v.Moniker() != "testapp" {
		t.Fatalf("bad locale extraction: %q %q %q", v.PackageName(), v.Publisher(), v.Moniker())
	}
	if len(v.Installers) != 2 {
		t.Fatalf("want 2 installers, got %d", len(v.Installers))
	}
	// Root default merged into first installer, not overriding the second.
	if got := v.Installers[0]["InstallerType"]; got != "zip" {
		t.Errorf("installer[0] InstallerType = %v, want zip (merged root default)", got)
	}
	if got := v.Installers[1]["InstallerType"]; got != "msi" {
		t.Errorf("installer[1] InstallerType = %v, want msi (own value kept)", got)
	}
	if got := v.Installers[0]["NestedInstallerType"]; got != "portable" {
		t.Errorf("NestedInstallerType not merged: %v", got)
	}
	// Meta keys must not leak into installers.
	if _, leaked := v.Installers[0]["ManifestType"]; leaked {
		t.Error("ManifestType leaked into installer")
	}
	if got := v.ProductCodes(); len(got) != 1 || got[0] != "{ABC-123}" {
		t.Errorf("ProductCodes = %v", got)
	}
	if got := v.Commands(); len(got) != 1 || got[0] != "testapp" {
		t.Errorf("Commands = %v", got)
	}
	if got := v.InstallerTypes(); len(got) != 3 { // zip, portable, msi
		t.Errorf("InstallerTypes = %v", got)
	}
}

func TestParseSingleton(t *testing.T) {
	singleton := `
PackageIdentifier: Test.Single
PackageVersion: "2.0"
PackageLocale: en-US
Publisher: P
PackageName: Single
License: MIT
ShortDescription: s
InstallerType: exe
Installers:
- Architecture: x64
  InstallerUrl: https://example.com/s.exe
  InstallerSha256: CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC
ManifestType: singleton
ManifestVersion: 1.6.0
`
	v, err := ParseFiles(map[string][]byte{"Test.Single.yaml": []byte(singleton)})
	if err != nil {
		t.Fatal(err)
	}
	if v.PackageVersion != "2.0" {
		t.Fatalf("PackageVersion = %q", v.PackageVersion)
	}
	if v.Publisher() != "P" || v.PackageName() != "Single" {
		t.Fatalf("locale split failed: %q %q", v.Publisher(), v.PackageName())
	}
	if got := v.Installers[0]["InstallerType"]; got != "exe" {
		t.Errorf("root InstallerType not merged: %v", got)
	}
	if _, leaked := v.DefaultLocale["InstallerType"]; leaked {
		t.Error("installer field leaked into DefaultLocale")
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.2.3", "1.2.4", -1},
		{"1.10", "1.9", 1},
		{"2.0", "2.0.1", -1},
		{"1.0.0-beta", "1.0.0", 1}, // suffix compares lexically after equal numbers
		{"117.0.1", "98.0.2", 1},
	}
	for _, c := range cases {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
