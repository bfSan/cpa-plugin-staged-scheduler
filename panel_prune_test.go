package main

import (
	"strings"
	"testing"
)

// The panel is an embedded document, so the save-time pruning invariants are
// pinned here rather than in a JS test runner. Each marker below guards one
// decision that, if silently inverted, would destroy a working configuration:
//
//   - pruning must be gated on a successful credential read, or a management
//     API blip would delete every account reference in every rule;
//   - disabled and cooling accounts must never be pruned, because both recover;
//   - a rule whose accounts have all disappeared must be left alone, since the
//     plugin rejects an empty stage and that rejection disables the whole plugin;
//   - what was pruned must be reported, or the configuration changes silently.
func TestPanelPrunesOnlyMissingAuthOnSave(t *testing.T) {
	required := []string{
		// The gate: no pruning without a trusted credential list.
		"let accountsLoaded = false;",
		"accountsLoaded = accounts.length > 0;",
		"if (!accountsLoaded) return { pruned: [], skipped: true, kept: [] };",
		"if (skipped) notes.push(\"凭证列表未就绪，未做任何自动移除\");",
		// Only file-absence removes an account.
		"const live = new Set(accounts.map(a => a.name));",
		"const gone = before.filter(n => !live.has(n));",
		"stage.accounts = before.filter(n => live.has(n));",
		// Disabled / unavailable are reported, never removed.
		"function reviewAccountsForSave(rules)",
		"const acc = byName.get(name);",
		"if (!acc || usable(acc)) return;",
		"有 \" + flagged.length + \" 个账号当前不可用（已保留，需人工确认）",
		// A fully-emptied rule is preserved rather than written back as an
		// empty stage, which the plugin rejects and which would disable it.
		"if (remaining === 0) {",
		"kept.push({ model, accounts: Array.from(goneAll) });",
		"有 \" + kept.length + \" 条规则的账号全部不存在，已原样保留需人工处理",
		// Pruning happens before the payload is built, and is announced.
		"const { pruned, skipped, kept } = pruneMissingAccounts(rules);",
		"已移除 \" + pruned.length + \" 个不存在的 auth 引用",
	}
	for _, marker := range required {
		if !strings.Contains(panelHTML, marker) {
			t.Fatalf("panel is missing save-pruning marker %q", marker)
		}
	}
}

// The pruning must never be reachable from the render path. Rendering a stage
// already unchecks accounts the catalog confirms the model is absent from; that
// is a local edit which only lands on save, and it must stay separate from the
// save-time removal of accounts whose file is gone.
func TestPanelPruningIsSaveOnly(t *testing.T) {
	if !strings.Contains(panelHTML, "async function saveRules(){") {
		t.Fatal("saveRules is missing")
	}
	saveAt := strings.Index(panelHTML, "async function saveRules(){")
	pruneAt := strings.Index(panelHTML, "function pruneMissingAccounts(rules){")
	if pruneAt < 0 {
		t.Fatal("pruneMissingAccounts is missing")
	}
	if pruneAt > saveAt {
		t.Fatal("pruneMissingAccounts must be defined before saveRules uses it")
	}
	// The render path still only collects names for a toast; it must not call
	// the pruner.
	if strings.Contains(panelHTML, "pruneMissingAccounts(rules);\n  renderEditor") {
		t.Fatal("pruning must not run during rendering")
	}
}

// A stage the operator left empty must still be reported by the plugin rather
// than silently accepted, because pruning could otherwise produce one and the
// operator would see a saved configuration that the plugin refuses to register.
func TestPluginStillRejectsEmptyStage(t *testing.T) {
	plugin := newSchedulerPlugin()
	err := plugin.Reconfigure([]byte(`
rules:
  glm-5.3:
    strategy: staged
    stages:
      - name: primary
        mode: first
        accounts: []
`))
	if err == nil {
		t.Fatal("plugin accepted an empty stage; pruning could now write a configuration that disables it")
	}
	if !strings.Contains(err.Error(), "lists no accounts") {
		t.Fatalf("error = %v, want it to name the empty stage", err)
	}
}
