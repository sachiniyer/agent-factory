package config

import (
	"bytes"
	"strings"
	"testing"

	aflog "github.com/sachiniyer/agent-factory/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProjectUnknownLeafWarnsOnTypos is the regression test for the silent-drop
// bug on the personal per-project structured-table surface: a hand-edited
// typo'd leaf (modde, walll_percent) was silently discarded by Go's non-strict
// unmarshalling, so the table parsed with err = nil and contributed nothing
// with no diagnostic — unlike the sibling in-repo [docker]/[ssh] surface
// (#4599) and the global strict probe. After the fix every typo row loads
// with NO error (warn now, reject later), warns naming the typo'd leaf, its
// table, and the likely intended key, and the leaf is still ignored — the
// typed decode discards the typo'd value exactly as before, only the silence
// is removed. [account_handoff] is the structured personal table under test;
// [root_agent] no longer participates (#8247).
func TestProjectUnknownLeafWarnsOnTypos(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantKey     string
		wantSuggest string
	}{
		{
			name:        "modde typo (mode misspelled)",
			body:        "[account_handoff]\nmodde = 'shadow'\n",
			wantKey:     "modde",
			wantSuggest: "mode",
		},
		{
			name:        "walll_percent typo (wall_percent misspelled)",
			body:        "[account_handoff]\nwalll_percent = 90\n",
			wantKey:     "walll_percent",
			wantSuggest: "wall_percent",
		},
		{
			name:        "disable spelled wrong (confirm_walll = false)",
			body:        "[account_handoff]\nconfirm_walll = false\n",
			wantKey:     "confirm_walll",
			wantSuggest: "confirm_wall",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, project := registeredTestProject(t)
			path := writePersonalConfig(t, project.ID, tc.body)
			resetUnknownTableLeafWarnings()
			warnings := captureLog(t, &aflog.WarningLog)

			cfg, err := LoadProjectConfig(project.ID)
			require.NoError(t, err, "an unknown leaf must warn, not fail the load")
			require.NotNil(t, cfg)
			assert.True(t, cfg.IsSet("account_handoff"), "the table itself still counts as present")

			logged := warnings.String()
			assert.Contains(t, logged, tc.wantKey, "warning must name the typo'd leaf")
			assert.Contains(t, logged, "account_handoff", "warning must name the table")
			assert.Contains(t, logged, "unknown key", "warning must call out the unknown key")
			assert.Contains(t, logged, "ignored", "warning must say the leaf is ignored")
			assert.Contains(t, logged, "config still loads", "warning must say the config still loads")
			assert.Contains(t, logged, `did you mean "`+tc.wantSuggest+`"?`,
				"warning must suggest the likely intended key")
			assert.Contains(t, logged, "personal project config",
				"warning must label the personal layer, not the in-repo one")
			assert.Contains(t, logged, path, "warning must name the personal config file")
		})
	}
}

// TestProjectUnknownLeafInteractiveWarning pins the CLI stderr surface: with
// an interactive writer installed, the unknown-leaf warning is printed there
// as well as logged, once per process across repeated loads, while the load
// succeeds. A nil writer (daemon, TUI) keeps it log-only. The full message
// format — file path, typo'd leaf, table, did-you-mean — is pinned on its
// stable parts so the CLI/doctor surfaces stay stable.
func TestProjectUnknownLeafInteractiveWarning(t *testing.T) {
	_, _, project := registeredTestProject(t)
	path := writePersonalConfig(t, project.ID, "[account_handoff]\nmodde = 'shadow'\n")
	warnings := captureLog(t, &aflog.WarningLog)
	var stderr bytes.Buffer
	SetInteractiveWarningWriter(&stderr)
	t.Cleanup(func() { SetInteractiveWarningWriter(nil) })

	for range 2 {
		cfg, err := LoadProjectConfig(project.ID)
		require.NoError(t, err)
		require.NotNil(t, cfg)
	}

	printed := stderr.String()
	assert.True(t, strings.HasPrefix(printed,
		"warning: personal project config "+path+`: unknown key "modde" under "account_handoff" is ignored; did you mean "mode"? the config still loads`),
		"the warning must keep its stable prefix; got %q", printed)
	assert.Equal(t, 1, strings.Count(printed, `unknown key "modde"`),
		"printed once, not once per load")
	assert.Equal(t, 1, strings.Count(warnings.String(), `unknown key "modde"`),
		"logged once, not once per load")

	SetInteractiveWarningWriter(nil)
	resetUnknownTableLeafWarnings()
	stderr.Reset()
	_, err := LoadProjectConfig(project.ID)
	require.NoError(t, err)
	assert.Empty(t, stderr.String(), "a nil writer keeps the warning log-only")
}

// TestProjectUnknownLeavesReported: the loaded config reports each unknown
// leaf with its suggestion on every load — not just the first, which is all
// the memoized warning covers — so af doctor can list it. A clean file reports
// none.
func TestProjectUnknownLeavesReported(t *testing.T) {
	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, "[account_handoff]\nmodde = 'shadow'\nwalll_percent = 90\n")
	for range 2 {
		cfg, err := LoadProjectConfig(project.ID)
		require.NoError(t, err)
		leaves := cfg.UnknownLeaves()
		require.Len(t, leaves, 2)
		assert.Equal(t, []string{"account_handoff.modde", "account_handoff.walll_percent"},
			[]string{leaves[0].Table + "." + leaves[0].Key, leaves[1].Table + "." + leaves[1].Key})
		assert.Equal(t, "mode", leaves[0].Suggestion)
		assert.Equal(t, "wall_percent", leaves[1].Suggestion)
		assert.Contains(t, leaves[0].Message, `did you mean "mode"?`)
		assert.Contains(t, leaves[1].Message, `did you mean "wall_percent"?`)
	}

	// A clean file reports no leaves.
	writePersonalConfig(t, project.ID, "[account_handoff]\nmode = 'shadow'\nwall_percent = 90\n")
	cfg, err := LoadProjectConfig(project.ID)
	require.NoError(t, err)
	assert.Empty(t, cfg.UnknownLeaves())
}

// TestProjectUnknownLeafCorrectKeysNoWarn confirms the fix does not warn on
// valid leaves and that their values round-trip through the typed decode
// unchanged. Case-folded spellings load cleanly (matching the typed decoder's
// case-insensitive field matching), an empty [account_handoff] table sets
// nothing and warns nothing, and a personal file with no [account_handoff]
// table produces no warning.
func TestProjectUnknownLeafCorrectKeysNoWarn(t *testing.T) {
	t.Run("lowercase", func(t *testing.T) {
		_, _, project := registeredTestProject(t)
		writePersonalConfig(t, project.ID, "[account_handoff]\nmode = 'shadow'\nwall_percent = 90\n")
		resetUnknownTableLeafWarnings()
		warnings := captureLog(t, &aflog.WarningLog)
		cfg, err := LoadProjectConfig(project.ID)
		require.NoError(t, err)
		require.NotNil(t, cfg)
		assert.Equal(t, "shadow", cfg.AccountHandoff.Mode)
		assert.Equal(t, 90, cfg.AccountHandoff.WallPercent)
		assert.Empty(t, warnings.String(), "correct leaves must not warn")
		assert.Empty(t, cfg.UnknownLeaves())
	})

	t.Run("case-insensitive", func(t *testing.T) {
		_, _, project := registeredTestProject(t)
		writePersonalConfig(t, project.ID, "[account_handoff]\nMode = 'shadow'\nWALL_PERCENT = 90\n")
		resetUnknownTableLeafWarnings()
		warnings := captureLog(t, &aflog.WarningLog)
		cfg, err := LoadProjectConfig(project.ID)
		require.NoError(t, err)
		// The typed decode matches field names case-insensitively, and the
		// leaf check lowercases before lookup — so these spellings decode and
		// do NOT earn a warning.
		assert.Equal(t, "shadow", cfg.AccountHandoff.Mode, "Mode is case-insensitively decoded")
		assert.Equal(t, 90, cfg.AccountHandoff.WallPercent, "WALL_PERCENT is case-insensitively decoded")
		assert.Empty(t, warnings.String(), "case-folded correct spellings must not warn")
		assert.Empty(t, cfg.UnknownLeaves())
	})

	t.Run("empty table", func(t *testing.T) {
		_, _, project := registeredTestProject(t)
		writePersonalConfig(t, project.ID, "[account_handoff]\n")
		resetUnknownTableLeafWarnings()
		warnings := captureLog(t, &aflog.WarningLog)
		cfg, err := LoadProjectConfig(project.ID)
		require.NoError(t, err)
		assert.True(t, cfg.IsSet("account_handoff"), "an empty [account_handoff] table is still present")
		assert.Empty(t, warnings.String(), "an empty table must not warn")
		assert.Empty(t, cfg.UnknownLeaves())
	})

	t.Run("no table", func(t *testing.T) {
		_, _, project := registeredTestProject(t)
		writePersonalConfig(t, project.ID, "default_program = \"codex\"\n")
		resetUnknownTableLeafWarnings()
		warnings := captureLog(t, &aflog.WarningLog)
		cfg, err := LoadProjectConfig(project.ID)
		require.NoError(t, err)
		assert.False(t, cfg.IsSet("account_handoff"), "no [account_handoff] table means it is unset")
		assert.Empty(t, warnings.String(), "a file without [account_handoff] must not warn")
		assert.Empty(t, cfg.UnknownLeaves())
	})
}

// TestProjectUnknownLeavesMixedWithCorrectKeys confirms a typo'd leaf does not
// suppress the correctly-spelled sibling: mode still decodes while the typo'd
// walll_percent is ignored and warned about, exactly as the in-repo
// [docker]/[ssh] behavior is under [docker] image + runargs.
func TestProjectUnknownLeavesMixedWithCorrectKeys(t *testing.T) {
	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, "[account_handoff]\nmode = 'shadow'\nwalll_percent = 90\nwall_percent = 85\n")
	resetUnknownTableLeafWarnings()
	warnings := captureLog(t, &aflog.WarningLog)

	cfg, err := LoadProjectConfig(project.ID)
	require.NoError(t, err)
	assert.Equal(t, "shadow", cfg.AccountHandoff.Mode, "the correctly-spelled mode still applies")
	assert.Equal(t, 85, cfg.AccountHandoff.WallPercent, "the correctly-spelled wall_percent wins; the typo'd leaf is ignored")

	assert.Contains(t, warnings.String(), `unknown key "walll_percent"`)
	assert.NotContains(t, warnings.String(), `"wall_percent" is ignored`,
		"the correctly-spelled leaf must not be warned about")

	leaves := cfg.UnknownLeaves()
	require.Len(t, leaves, 1)
	assert.Equal(t, "walll_percent", leaves[0].Key)
	assert.Equal(t, "wall_percent", leaves[0].Suggestion)
}

// TestProjectUnknownLeafDoesNotFailTheLoad keeps the warn-only contract: a
// personal file whose [account_handoff] table holds unknown leaves alongside
// correct ones still loads, with every unknown leaf reported in sorted order.
func TestProjectUnknownLeafDoesNotFailTheLoad(t *testing.T) {
	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, "[account_handoff]\nmode = 'shadow'\nfuture_policy = 'keep'\nmodde = 'live'\n")
	resetUnknownTableLeafWarnings()
	warnings := captureLog(t, &aflog.WarningLog)

	cfg, err := LoadProjectConfig(project.ID)
	require.NoError(t, err, "warn-only: the load must succeed so rollback tolerance holds")
	require.NotNil(t, cfg)
	assert.Equal(t, "shadow", cfg.AccountHandoff.Mode, "the correctly-spelled mode still applies")
	// Both unknown leaves are reported and warned, in sorted order.
	assert.Contains(t, warnings.String(), `unknown key "modde"`)
	assert.Contains(t, warnings.String(), `unknown key "future_policy"`)
	leaves := cfg.UnknownLeaves()
	require.Len(t, leaves, 2)
	assert.Equal(t, []string{"account_handoff.future_policy", "account_handoff.modde"},
		[]string{leaves[0].Table + "." + leaves[0].Key, leaves[1].Table + "." + leaves[1].Key})
}

// TestProjectUnknownLeafDottedInlineTableShape verifies metadataForSource
// decodes a TOML inline-table [account_handoff] (account_handoff = {...}) as
// map[string]any so the leaf check's type assertion holds for that spelling
// too — the same property TestAuditNestedTypoShapeTOML pins for [docker]. A
// dotted account_handoff = { modde = 'x' } must warn just like the
// [account_handoff] header form.
func TestProjectUnknownLeafDottedInlineTableShape(t *testing.T) {
	t.Run("inline table warns", func(t *testing.T) {
		_, _, project := registeredTestProject(t)
		writePersonalConfig(t, project.ID, "account_handoff = { modde = 'shadow' }\n")
		resetUnknownTableLeafWarnings()
		warnings := captureLog(t, &aflog.WarningLog)
		cfg, err := LoadProjectConfig(project.ID)
		require.NoError(t, err)
		require.NotNil(t, cfg)
		assert.Contains(t, warnings.String(), `unknown key "modde"`,
			"the inline-table form must be walked the same as the [header] form")
	})

	t.Run("shape is map[string]any", func(t *testing.T) {
		body := "account_handoff = { modde = 'shadow' }\n"
		metadata, err := metadataForSource([]byte(body), "config.toml", FormatTOML)
		require.NoError(t, err)
		sub, ok := metadata.shape["account_handoff"].(map[string]any)
		require.True(t, ok, `shape["account_handoff"] must be map[string]any for an inline table`)
		assert.Contains(t, sub, "modde", "the typo'd leaf must be present in the shape")
	})
}

// TestProjectPersonalAllowedTableLeavesMatchStruct is the drift guard for the
// personal table leaf allowlist, mirroring
// TestInRepoAllowedTableLeavesMatchStructs: projectPersonalAllowedTableLeaves
// must be exactly the leaf keys derived from the struct tags of each personal
// table type (AccountHandoffConfig). A future field added without
// acknowledging the new leaf here fails this test demanding an explicit
// update; a hand-maintained literal that drops a field (the #1817 class)
// fails because the literal is missing the struct's field.
func TestProjectPersonalAllowedTableLeavesMatchStruct(t *testing.T) {
	want := map[string]map[string]bool{
		"account_handoff": {
			"mode": true, "include_pinned": true, "target_order": true,
			"confirm_wall": true, "wall_percent": true,
			"move_idle_at_percent": true, "prefer_below_percent": true,
			"probe_ttl": true, "default_login": true, "require_carry": true,
			"exclude_sessions": true, "max_moves": true,
			"max_moves_window": true, "refused_backoff": true,
			"on_failure": true, "report_to": true,
		},
		"hook_credentials": {
			"agent":              true,
			"push":               true,
			"push_token_command": true,
			"push_token_file":    true,
		},
	}
	assert.Equal(t, want, projectPersonalAllowedTableLeaves,
		"projectPersonalAllowedTableLeaves must match the personal table types' struct tags")
}

// TestProjectUnknownLeafWarningsMemoIsPerSource confirms the warning is
// memoized per (file, table, leaf): a second distinct offending leaf in the
// same file still warns, a re-load of the same file/leaf stays silent, and a
// different file with the same leaf warns independently — the same once-per-
// source contract the in-repo loader and the daemon's repeated loads rely on.
func TestProjectUnknownLeafWarningsMemoIsPerSource(t *testing.T) {
	_, _, project := registeredTestProject(t)
	writePersonalConfig(t, project.ID, "[account_handoff]\nmodde = 'shadow'\nwalll_percent = 90\n")
	resetUnknownTableLeafWarnings()
	warnings := captureLog(t, &aflog.WarningLog)

	// First load: both leaves warn.
	_, err := LoadProjectConfig(project.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(warnings.String(), `unknown key "modde"`))
	assert.Equal(t, 1, strings.Count(warnings.String(), `unknown key "walll_percent"`))

	// Second load of the same file: neither warns again.
	_, err = LoadProjectConfig(project.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(warnings.String(), `unknown key "modde"`),
		"the same (file,table,leaf) warns exactly once per process")
	assert.Equal(t, 1, strings.Count(warnings.String(), `unknown key "walll_percent"`))

	// A different file with the same leaf warns independently.
	_, _, other := registeredTestProject(t)
	writePersonalConfig(t, other.ID, "[account_handoff]\nmodde = 'live'\n")
	_, err = LoadProjectConfig(other.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(warnings.String(), `unknown key "modde"`),
		"a distinct file with the same leaf warns a second time")
}
