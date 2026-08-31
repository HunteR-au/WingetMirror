package scraper

import (
	"os"
	"path/filepath"
	"testing"

	"wingetmirror/internal/manifest"
)

func testBlacklist(t *testing.T, yaml string) *Blacklist {
	t.Helper()
	path := filepath.Join(t.TempDir(), "blacklist.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := LoadBlacklist(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mkVersion(id, name, publisher string) *manifest.Version {
	return &manifest.Version{
		PackageIdentifier: id,
		PackageVersion:    "1.0",
		DefaultLocale: map[string]any{
			"PackageName": name,
			"Publisher":   publisher,
		},
	}
}

func TestBlacklistHanScript(t *testing.T) {
	b := testBlacklist(t, "blockedScripts: [Han]\n")

	// Chinese characters in the default locale must block.
	if _, blocked := b.BlockReason(mkVersion("Baidu.BaiduNetdisk", "百度网盘", "百度")); !blocked {
		t.Error("Chinese PackageName not blocked")
	}
	// Chinese characters in the identifier must block even pre-manifest.
	if _, blocked := b.BlockReasonID("某公司.某软件"); !blocked {
		t.Error("Chinese identifier not blocked")
	}
	// Pure-Latin western package must pass.
	if reason, blocked := b.BlockReason(mkVersion("7zip.7zip", "7-Zip", "Igor Pavlov")); blocked {
		t.Errorf("7zip wrongly blocked: %s", reason)
	}
	// Japanese kanji are Han script too — that is by design (kana are not).
	if _, blocked := b.BlockReason(mkVersion("X.Y", "日本語ソフト", "P")); !blocked {
		t.Error("kanji name not blocked")
	}
}

func TestBlacklistPublishers(t *testing.T) {
	b := testBlacklist(t, `
publishers:
  - Valve
  - Epic Games
  - Electronic Arts
packages:
  - Amazon.Games
`)
	cases := []struct {
		id, name, pub string
		blocked       bool
	}{
		{"Valve.Steam", "Steam", "Valve Corporation", true},          // ID segment + publisher word
		{"EpicGames.EpicGamesLauncher", "Epic Games Launcher", "Epic Games, Inc.", true}, // spaces ignored on ID segment
		{"ElectronicArts.EADesktop", "EA app", "Electronic Arts", true},
		{"Amazon.Games", "Amazon Games", "Amazon", true},   // exact package
		{"Amazon.Kindle", "Kindle", "Amazon", false},       // same publisher, not listed
		{"SomeDev.TeamViewer", "TeamViewer", "TeamViewer", false},
		{"Valvesoftware.Something", "X", "Valvesoft", false}, // "Valve" is not a whole word/segment
	}
	for _, c := range cases {
		reason, blocked := b.BlockReason(mkVersion(c.id, c.name, c.pub))
		if blocked != c.blocked {
			t.Errorf("%s: blocked=%v (want %v) reason=%q", c.id, blocked, c.blocked, reason)
		}
	}
}

func TestBlacklistPatterns(t *testing.T) {
	b := testBlacklist(t, "patterns: ['^RiotGames\\.', 'minecraft']\n")
	if _, blocked := b.BlockReasonID("RiotGames.LeagueOfLegends.EUW"); !blocked {
		t.Error("pattern anchor failed")
	}
	if _, blocked := b.BlockReasonID("Mojang.MinecraftLauncher"); !blocked {
		t.Error("case-insensitive pattern failed")
	}
	if _, blocked := b.BlockReasonID("Git.Git"); blocked {
		t.Error("Git.Git wrongly blocked")
	}
}

func TestBlacklistUnknownScript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.yaml")
	os.WriteFile(path, []byte("blockedScripts: [Klingon]\n"), 0o644)
	if _, err := LoadBlacklist(path); err == nil {
		t.Fatal("unknown script name must fail loading")
	}
}

// TestExampleBlacklist loads the checked-in blacklist.example.yaml and pins
// its key policy decisions so future edits can't silently break them.
func TestExampleBlacklist(t *testing.T) {
	b, err := LoadBlacklist(filepath.Join("..", "..", "blacklist.example.yaml"))
	if err != nil {
		t.Fatalf("example blacklist does not load: %v", err)
	}
	if b.RuleCount() == 0 {
		t.Fatal("example blacklist has no rules")
	}

	blocked := []struct{ id, name, pub string }{
		{"Valve.Steam", "Steam", "Valve Corporation"},
		{"EpicGames.EpicGamesLauncher", "Epic Games Launcher", "Epic Games, Inc."}, // package-level
		{"Mojang.MinecraftLauncher", "Minecraft Launcher", "Mojang"},
		{"PrismLauncher.PrismLauncher", "Prism Launcher", "Prism Launcher Contributors"},
		{"DolphinEmulator.Dolphin", "Dolphin", "Dolphin Team"},
		{"Electrum.Electrum", "Electrum", "Electrum Technologies GmbH"},
		{"Kraken.KrakenDesktop", "Kraken Desktop", "Payward, Inc."},
		{"WeMod.WeMod", "WeMod", "WeMod"},
		{"WildfireGames.0AD", "0 A.D.", "Wildfire Games"},
		{"Nvidia.GeForceNow", "GeForce NOW", "NVIDIA Corporation"},
		{"Baidu.BaiduNetdisk", "百度网盘", "百度"}, // Han rule
	}
	for _, c := range blocked {
		if _, isBlocked := b.BlockReason(mkVersion(c.id, c.name, c.pub)); !isBlocked {
			t.Errorf("%s should be blocked by the example blacklist", c.id)
		}
	}

	kept := []struct{ id, name, pub string }{
		{"EpicGames.RADDebugger", "RAD Debugger", "Epic Games Tools"}, // dev tools kept
		{"EpicGames.EpicOnlineServicesSDK.CSharp", "EOS SDK", "Epic Games, Inc."},
		{"Nvidia.CUDA", "CUDA Toolkit", "NVIDIA Corporation"},
		{"Amazon.Kindle", "Kindle", "Amazon"},
		{"Axosoft.GitKraken", "GitKraken", "Axosoft"},
		{"simonmichael.hledger", "hledger", "Simon Michael"},
		{"Cryptomator.Cryptomator", "Cryptomator", "Skymatic GmbH"},
		{"CE-Programming.CEmu", "CEmu", "CE Programming"}, // TI calculator emulator
		{"Unity.UnityHub", "Unity Hub", "Unity Technologies"},
		{"Discord.Discord", "Discord", "Discord Inc."},
		{"Git.Git", "Git", "The Git Development Community"},
	}
	for _, c := range kept {
		if reason, isBlocked := b.BlockReason(mkVersion(c.id, c.name, c.pub)); isBlocked {
			t.Errorf("%s wrongly blocked by the example blacklist: %s", c.id, reason)
		}
	}
}

func TestNilBlacklist(t *testing.T) {
	var b *Blacklist
	if b.RuleCount() != 0 {
		t.Error("nil RuleCount")
	}
	if _, blocked := b.BlockReasonID("X.Y"); blocked {
		t.Error("nil blacklist must not block")
	}
	if _, blocked := b.BlockReason(mkVersion("X.Y", "n", "p")); blocked {
		t.Error("nil blacklist must not block manifests")
	}
}
