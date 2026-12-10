package main

import (
	"strings"
	"testing"
)

// The panel is an embedded document rather than a separately compiled frontend,
// so keep the two important catalog-state invariants close to the Go build:
// transient registry failures must stay unknown, and a configured auth must be
// rendered even when the current catalog no longer confirms it.
func TestPanelPreservesUnknownAndConfiguredAuthCatalogStates(t *testing.T) {
	if strings.Contains(panelHTML, "map.set(a.name, new Set());") {
		t.Fatal("catalog request failures must not be represented as an empty model set")
	}
	for _, marker := range []string{
		"map.set(a.name, null);",
		"function modelSupportState(a, model)",
		"function stageAccountsFor(stage, model)",
		"stageAccountCatalogChip(a, editing)",
		"const { rows, dropped } = stageAccountsFor(stage, editing);",
		// The alias hint keeps a channel that serves the model under an alias
		// from being reported as a plain miss.
		"function channelAliasFor(model, provider)",
		"aliasHintChip(a, model)",
		// Cooling/temporary-absence must never drop a configured account:
		// membership history lives in the seen store, and the chip says why.
		"catalogSeenMerge(a.name, ids);",
		"冷却/暂缺",
	} {
		if !strings.Contains(panelHTML, marker) {
			t.Fatalf("panel is missing catalog-state marker %q", marker)
		}
	}
}
