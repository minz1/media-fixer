package agent_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/minz1/mendarr/internal/agent"
	"github.com/minz1/mendarr/internal/client"
	"github.com/minz1/mendarr/internal/db"
)

// TestToolRegistry_UniqueNames catches a copy-paste duplicate tool entry —
// two specs with the same Name would let one silently shadow the other in
// Dispatcher.Call's lookup.
func TestToolRegistry_UniqueNames(t *testing.T) {
	t.Parallel()
	seen := make(map[string]bool)
	for _, spec := range agent.ToolRegistry() {
		if seen[spec.Name] {
			t.Errorf("duplicate tool name %q in registry", spec.Name)
		}
		seen[spec.Name] = true
	}
}

// TestToolRegistry_HandlersAndSchemas verifies every registry entry is
// actually dispatchable and describes a valid OpenAI function schema — the
// two properties toolDefs/Dispatcher.Call depend on but the compiler alone
// doesn't check (a tool's Parameters is stored as `any`, so a malformed
// schema wouldn't fail to compile).
func TestToolRegistry_HandlersAndSchemas(t *testing.T) {
	t.Parallel()
	for _, spec := range agent.ToolRegistry() {
		t.Run(spec.Name, func(t *testing.T) {
			t.Parallel()
			checkToolSpec(t, spec)
		})
	}
}

func checkToolSpec(t *testing.T, spec agent.ToolSpec) {
	t.Helper()
	if spec.Handler == nil {
		t.Fatalf("%s: nil Handler", spec.Name)
	}
	if spec.Def == nil {
		t.Fatalf("%s: nil Def", spec.Name)
	}
	if spec.Def.Name != spec.Name {
		t.Errorf("%s: Def.Name = %q, want match", spec.Name, spec.Def.Name)
	}
	if spec.Def.Description == "" {
		t.Errorf("%s: empty description", spec.Name)
	}
	checkToolSchema(t, spec)
}

func checkToolSchema(t *testing.T, spec agent.ToolSpec) {
	t.Helper()
	raw, isRawJSON := spec.Def.Parameters.(json.RawMessage)
	if !isRawJSON {
		t.Fatalf("%s: Parameters is %T, want json.RawMessage", spec.Name, spec.Def.Parameters)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("%s: parameters not valid JSON: %v", spec.Name, err)
	}
	if schema[agent.JSONSchemaTypeKey] != agent.JSONSchemaTypeObject {
		t.Errorf(
			"%s: schema type = %v, want %v",
			spec.Name, schema[agent.JSONSchemaTypeKey], agent.JSONSchemaTypeObject,
		)
	}
	if _, hasProperties := schema["properties"]; !hasProperties {
		t.Errorf("%s: schema missing properties", spec.Name)
	}
}

// TestToolDefs_ExcludesApprovalTools verifies toolDefs (what the LLM can
// call) is exactly the registry minus riskApproval entries — the invariant
// that keeps an owner-approval-only action from ever being offered to the
// LLM as a directly-callable tool.
func TestToolDefs_ExcludesApprovalTools(t *testing.T) {
	t.Parallel()
	defNames := make(map[string]bool)
	for _, d := range agent.ToolDefsForTest() {
		defNames[d.Function.Name] = true
	}

	for _, spec := range agent.ToolRegistry() {
		wantOffered := spec.Risk != agent.RiskApproval
		if defNames[spec.Name] != wantOffered {
			t.Errorf("tool %q: offered=%v, want %v", spec.Name, defNames[spec.Name], wantOffered)
		}
	}
}

func TestScopedPromptsAndTools_CoverEveryCallableTool(t *testing.T) {
	t.Parallel()
	whats := []string{
		agent.WhatCantPlay,
		agent.WhatBuffering,
		agent.WhatMissingMedia,
		agent.WhatSubtitles,
		agent.WhatAudio,
		agent.WhatStuckRead,
		agent.WhatLoginFailed,
		agent.WhatOther,
		agent.RouteForTest(&db.Incident{What: agent.WhatOther, Title: "Arrival"}),
	}
	covered := make(map[string]bool)
	for _, what := range whats {
		recordScopedToolsForWhat(t, what, covered)
	}
	for _, spec := range agent.ToolRegistry() {
		if spec.Risk == agent.RiskApproval || spec.Risk == agent.RiskControl {
			continue
		}
		if !covered[spec.Name] {
			t.Errorf("callable tool %q never offered in any scoped what", spec.Name)
		}
	}
}

func recordScopedToolsForWhat(t *testing.T, what string, covered map[string]bool) {
	t.Helper()
	prompt := agent.SystemPromptForWhatTest(what, nil)
	for _, d := range agent.ToolDefsForWhatTest(what, nil) {
		name := d.Function.Name
		spec, ok := agent.SpecByNameForTest(name)
		if !ok {
			t.Fatalf("what=%s offered unknown tool %q", what, name)
		}
		if spec.Risk == agent.RiskApproval {
			t.Errorf("what=%s offered approval tool %q", what, name)
		}
		if spec.Risk == agent.RiskControl {
			continue
		}
		covered[name] = true
		if !strings.Contains(prompt, name) {
			t.Errorf("what=%s prompt never mentions offered tool %q", what, name)
		}
	}
}

func TestScopedPromptsAndTools_OmitIrrelevantSectionsAndTools(t *testing.T) {
	t.Parallel()
	cases := []struct {
		what         string
		forbidTools  []string
		forbidPrompt []string
	}{
		{
			what: agent.WhatCantPlay,
			forbidTools: []string{
				"stream_alignment", "compare_releases", "bazarr_search_subtitles", "bazarr_resync_subtitle",
			},
			forbidPrompt: []string{
				"--- Stuck read", "--- Buffering / low quality", "--- Subtitles", "--- Infrastructure/connectivity",
				"--- Audio",
			},
		},
		{
			what: agent.WhatAudio,
			forbidTools: []string{
				"arr_search_missing", "refresh_decypharr_links", "decypharr_repair_sweep", "restart_jellyfin",
				"restart_decypharr", "jellyfin_library_scan", "sonarr_rescan", "radarr_rescan",
				"bazarr_search_subtitles",
			},
			forbidPrompt: []string{
				"--- Stuck read", "--- Buffering / low quality", "--- Subtitles", "--- Infrastructure/connectivity",
			},
		},
		{
			what: agent.WhatBuffering,
			forbidTools: []string{
				"probe_streams", "stream_alignment", "bazarr_search_subtitles", "bazarr_resync_subtitle",
			},
			forbidPrompt: []string{
				"--- Stuck read", "--- Subtitles", "--- Infrastructure/connectivity",
			},
		},
		{
			what: agent.WhatSubtitles,
			forbidTools: []string{
				"restart_jellyfin", "jellyfin_library_scan", "arr_search_missing", "decypharr_repair_sweep",
			},
			forbidPrompt: []string{
				"--- Stuck read", "--- Buffering / low quality", "--- Infrastructure/connectivity",
			},
		},
		{
			what: agent.WhatStuckRead,
			forbidTools: []string{
				"dd_readability_test", "list_directory", "probe_streams",
				"stream_alignment", "bazarr_search_subtitles",
			},
			forbidPrompt: []string{
				"--- Playback problems", "--- Buffering / low quality",
				"--- Subtitles", "--- Infrastructure/connectivity",
			},
		},
		{
			what: agent.WhatLoginFailed,
			forbidTools: []string{
				"dd_readability_test", "arr_search_missing", "bazarr_search_subtitles", "jellyfin_search",
			},
			forbidPrompt: []string{
				"--- Playback problems", "--- Stuck read", "--- Buffering / low quality", "--- Subtitles",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.what, func(t *testing.T) {
			t.Parallel()
			prompt := agent.SystemPromptForWhatTest(tc.what, nil)
			defs := agent.ToolDefsForWhatTest(tc.what, nil)
			offered := make(map[string]bool, len(defs))
			for _, d := range defs {
				offered[d.Function.Name] = true
			}
			for _, tool := range tc.forbidTools {
				if offered[tool] {
					t.Errorf("what=%s should not offer %q", tc.what, tool)
				}
			}
			for _, forbidden := range tc.forbidPrompt {
				if strings.Contains(prompt, forbidden) {
					t.Errorf("what=%s prompt should omit %q", tc.what, forbidden)
				}
			}
		})
	}
}

func TestScopedTools_FilterUnconfiguredClients(t *testing.T) {
	t.Parallel()
	empty := &agent.Dispatcher{}
	defs := agent.ToolDefsForWhatTest(agent.WhatCantPlay, empty)
	if len(defs) != 1 || defs[0].Function.Name != "complete_diagnosis" {
		t.Fatalf("empty dispatcher offered %d tools, want only complete_diagnosis", len(defs))
	}

	loki, err := client.NewLoki("http://loki", "", "")
	if err != nil {
		t.Fatal(err)
	}
	partial := &agent.Dispatcher{
		Jellyfin: client.NewJellyfin("http://jf", "k"),
		Loki:     loki,
	}
	pDefs := agent.ToolDefsForWhatTest(agent.WhatCantPlay, partial)
	names := make(map[string]bool, len(pDefs))
	for _, d := range pDefs {
		names[d.Function.Name] = true
	}
	for _, want := range []string{"jellyfin_playback_info", "loki_query", "complete_diagnosis"} {
		if !names[want] {
			t.Errorf("partial dispatcher missing %q", want)
		}
	}
	for _, omit := range []string{
		"dd_readability_test", "arr_media_status", "get_torrent_state", "bazarr_search_subtitles",
	} {
		if names[omit] {
			t.Errorf("partial dispatcher should omit unconfigured tool %q", omit)
		}
	}
}

func TestToolGroups_MatchRegistry(t *testing.T) {
	t.Parallel()
	var grouped []string
	for _, g := range agent.ToolGroupNamesForTest() {
		grouped = append(grouped, g...)
	}
	reg := agent.ToolRegistry()
	regNames := make([]string, len(reg))
	for i, spec := range reg {
		regNames[i] = spec.Name
	}
	if !slices.Equal(grouped, regNames) {
		t.Errorf("toolGroups names = %v, want %v", grouped, regNames)
	}
}

func TestSpecMeta_MatchesRegistryWithoutBuildingSchemas(t *testing.T) {
	t.Parallel()
	empty := &agent.Dispatcher{}
	for _, spec := range agent.ToolRegistry() {
		meta, ok := agent.SpecMetaByNameForTest(spec.Name)
		if !ok {
			t.Fatalf("specByName(%q) not found", spec.Name)
		}
		if meta.Def != nil {
			t.Errorf("%s: specByName built schema Def, want nil", spec.Name)
		}
		if meta.Risk != spec.Risk || meta.Impact != spec.Impact ||
			meta.Scopes != spec.Scopes || meta.UserPhrase != spec.UserPhrase {
			t.Errorf("%s: meta mismatch: got (%v,%v,%v,%q) want (%v,%v,%v,%q)",
				spec.Name, meta.Risk, meta.Impact, meta.Scopes, meta.UserPhrase,
				spec.Risk, spec.Impact, spec.Scopes, spec.UserPhrase)
		}
		if (meta.Handler == nil) != (spec.Handler == nil) || (meta.Needs == nil) != (spec.Needs == nil) {
			t.Errorf("%s: handler/needs presence mismatch", spec.Name)
		}
		if spec.Needs != nil {
			r1, m1 := spec.Needs(empty)
			r2, m2 := meta.Needs(empty)
			if r1 != r2 || m1 != m2 {
				t.Errorf("%s: Needs(empty) = (%q,%v), want (%q,%v)", spec.Name, r2, m2, r1, m1)
			}
		}
		if agent.BoundForTest(meta) != agent.BoundForTest(spec) ||
			agent.DisruptiveForTest(meta) != agent.DisruptiveForTest(spec) {
			t.Errorf("%s: bound/disruptive mismatch", spec.Name)
		}
	}
}

func TestArrSearchMissing_PromptMatchesClassify(t *testing.T) {
	t.Parallel()
	for _, what := range []string{agent.WhatCantPlay, agent.WhatMissingMedia, agent.WhatBuffering} {
		prompt := agent.SystemPromptForWhatTest(what, nil)
		if strings.Contains(prompt, "1800+") {
			t.Errorf("what=%s prompt still contains contradictory verify_after_seconds 1800+", what)
		}
		_, missing, found := strings.Cut(prompt, "--- Content is missing entirely")
		if !found {
			t.Fatalf("what=%s prompt missing Content is missing entirely section", what)
		}
		section, _, _ := strings.Cut(missing, "\n---")
		if !strings.Contains(section, "unset/0") {
			t.Errorf("what=%s missing-content section does not instruct leaving verify_after_seconds unset/0", what)
		}
	}
	spec, ok := agent.SpecByNameForTest(agent.ToolArrSearchMissing)
	if !ok {
		t.Fatal("missing arr_search_missing spec")
	}
	if strings.Contains(spec.Def.Description, "see the systemPrompt guidance on verify_after_seconds") {
		t.Errorf("arr_search_missing description still points to removed verify_after_seconds guidance: %q",
			spec.Def.Description)
	}
}

// TestEscalateActionEnum_RemoveAndSearchHasApprovalTool ties the
// escalate_action enum to a concrete registry entry: if the
// arr_remove_and_search tool were renamed or dropped from the registry
// without updating the enum (or vice versa), PlanEscalation/RunEscalation
// would silently fail at runtime instead of at build/test time.
func TestEscalateActionEnum_RemoveAndSearchHasApprovalTool(t *testing.T) {
	t.Parallel()
	spec, ok := agent.SpecByNameForTest(agent.ToolArrRemoveAndSearchName)
	if !ok {
		t.Fatalf("registry has no entry for %q", agent.ToolArrRemoveAndSearchName)
	}
	if spec.Risk != agent.RiskApproval {
		t.Errorf("%s: risk = %v, want RiskApproval", agent.ToolArrRemoveAndSearchName, spec.Risk)
	}

	found := false
	for _, v := range agent.EscalateActionEnumForTest() {
		if v == agent.EscalateRemoveAndSearch {
			found = true
		}
	}
	if !found {
		t.Errorf("escalateActionEnum() missing %q", agent.EscalateRemoveAndSearch)
	}
}

func TestRegistry_EveryWriteToolHasUserPhrase(t *testing.T) {
	t.Parallel()
	for _, spec := range agent.ToolRegistry() {
		if (spec.Risk == agent.RiskWrite || spec.Risk == agent.RiskApproval) && spec.UserPhrase == "" {
			t.Errorf("%s: empty UserPhrase", spec.Name)
		}
	}
}

func TestUserPhrase_Values(t *testing.T) {
	t.Parallel()
	want := map[string]string{
		"refresh_decypharr_links": "fixing the media storage",
		"decypharr_repair_sweep":  "fixing the media storage",
		"decypharr_cache_cleanup": "fixing the media storage",
		"decypharr_recheck":       "fixing the media storage",
		"restart_decypharr":       "fixing the media storage",
		"clear_jellyfin_cache":    "reloading the app",
		"jellyfin_refresh_item":   "reloading the app",
		"restart_jellyfin":        "reloading the app",
		"jellyfin_library_scan":   "updating the library",
		"sonarr_rescan":           "updating the library",
		"radarr_rescan":           "updating the library",
		"arr_search_missing":      "looking for a new copy",
		"arr_remove_and_search":   "looking for a new copy",
		"remove_and_search":       "looking for a new copy",
		"nope":                    "",
	}
	for _, spec := range agent.ToolRegistry() {
		if spec.Risk == agent.RiskRead {
			want[spec.Name] = ""
			break
		}
	}
	for tool, phrase := range want {
		if got := agent.UserPhrase(tool); got != phrase {
			t.Errorf("UserPhrase(%q) = %q, want %q", tool, got, phrase)
		}
	}
}

func TestA6_ThreeListsOneRegistry(t *testing.T) {
	t.Parallel()
	wantDisruptive := []string{
		"restart_decypharr", "restart_jellyfin", "jellyfin_library_scan",
		"decypharr_cache_cleanup", "decypharr_repair_sweep", "refresh_decypharr_links",
	}
	var gotDisruptive []string
	for _, spec := range agent.ToolRegistry() {
		if agent.DisruptiveForTest(spec) {
			gotDisruptive = append(gotDisruptive, spec.Name)
		}
	}
	slices.Sort(wantDisruptive)
	slices.Sort(gotDisruptive)
	if !slices.Equal(gotDisruptive, wantDisruptive) {
		t.Errorf("disruptive = %v, want %v", gotDisruptive, wantDisruptive)
	}

	wantTier := map[string]agent.LiveTier{
		"jellyfin_search":         agent.LiveTierRead,
		"jellyfin_playback_info":  agent.LiveTierRead,
		"jellyfin_list_episodes":  agent.LiveTierRead,
		"jellyfin_scan_status":    agent.LiveTierRead,
		"jellyfin_sessions":       agent.LiveTierRead,
		"dd_readability_test":     agent.LiveTierRead,
		"probe_streams":           agent.LiveTierRead,
		"stream_alignment":        agent.LiveTierRead,
		"list_alternatives":       agent.LiveTierRead,
		"subtitle_extract_test":   agent.LiveTierRead,
		"get_torrent_state":       agent.LiveTierRead,
		"loki_query":              agent.LiveTierRead,
		"list_directory":          agent.LiveTierRead,
		"get_disk_info":           agent.LiveTierRead,
		"get_repair_status":       agent.LiveTierRead,
		"get_repair_health":       agent.LiveTierRead,
		"arr_media_status":        agent.LiveTierRead,
		"arr_grab_history":        agent.LiveTierRead,
		"refresh_decypharr_links": agent.LiveTierWrite,
		"decypharr_repair_sweep":  agent.LiveTierWrite,
		"decypharr_cache_cleanup": agent.LiveTierWrite,
		"decypharr_recheck":       agent.LiveTierWrite,
		"sonarr_rescan":           agent.LiveTierWrite,
		"radarr_rescan":           agent.LiveTierWrite,
		"clear_jellyfin_cache":    agent.LiveTierWrite,
		"arr_search_missing":      agent.LiveTierWrite,
		"bazarr_search_subtitles": agent.LiveTierWrite,
		"bazarr_resync_subtitle":  agent.LiveTierWrite,
		"restart_decypharr":       agent.LiveTierDisruptive,
		"restart_jellyfin":        agent.LiveTierDisruptive,
		"jellyfin_library_scan":   agent.LiveTierDisruptive,
		"arr_remove_and_search":   agent.LiveTierPreview,
		"compare_releases":        agent.LiveTierRead,
		"jellyfin_refresh_item":   agent.LiveTierWrite,
	}
	for name, want := range wantTier {
		got, ok := agent.LiveTierOf(name)
		if !ok || got != want {
			t.Errorf("LiveTierOf(%q) = %q, %v; want %q", name, got, ok, want)
		}
	}
	if _, ok := agent.LiveTierOf("complete_diagnosis"); ok {
		t.Error("complete_diagnosis must have no live tier")
	}
	excluded := []string{"complete_diagnosis"}
	for _, name := range excluded {
		if !agent.ExcludedFromLiveCheck(name) {
			t.Errorf("%s must be excluded from the live check", name)
		}
	}
	if len(wantTier) != len(agent.ToolNames())-len(excluded) {
		t.Errorf("table covers %d tools, registry has %d with %d excluded",
			len(wantTier), len(agent.ToolNames()), len(excluded))
	}
}

func TestRegistry_WriteToolsDeclareImpact(t *testing.T) {
	t.Parallel()
	for _, spec := range agent.ToolRegistry() {
		isWrite := spec.Risk == agent.RiskWrite
		hasImpact := spec.Impact != agent.ImpactNone
		if isWrite != hasImpact {
			t.Errorf("%s: write = %v but impact = %v", spec.Name, isWrite, spec.Impact)
		}
	}
}

func TestLiveTier_TotalOverTools(t *testing.T) {
	t.Parallel()
	for _, name := range agent.ToolNames() {
		_, ok := agent.LiveTierOf(name)
		if ok == agent.ExcludedFromLiveCheck(name) {
			t.Errorf("%s: LiveTierOf ok = %v, excluded = %v", name, ok, agent.ExcludedFromLiveCheck(name))
		}
	}
	if _, ok := agent.LiveTierOf("no_such_tool"); ok {
		t.Error("unknown tool must have no live tier")
	}
}

const shutdownBudgetMirror = 60 * time.Second

func TestRegistry_SideEffectBoundsFitShutdown(t *testing.T) {
	t.Parallel()
	bounded := 0
	for _, spec := range agent.ToolRegistry() {
		bound := agent.BoundForTest(spec)
		if bound == 0 {
			continue
		}
		bounded++
		if bound+3*agent.JournalWriteTimeoutForTest > shutdownBudgetMirror-5*time.Second {
			t.Errorf("%s: bound %v + 3 journal writes exceeds the shutdown budget less 5s", spec.Name, bound)
		}
		if strings.HasPrefix(spec.Name, "restart_") && bound >= client.MediaAgentTimeout {
			t.Errorf("%s: bound %v is not under the media-agent timeout %v", spec.Name, bound, client.MediaAgentTimeout)
		}
	}
	if bounded != 14 {
		t.Errorf("%d tools have a side-effect bound, want the 14 write tools", bounded)
	}
}
