package modcontrol

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"dont/internal/mods"
)

func TestGroupPreviewUsesOneCurrentWorldAndDoesNotWrite(t *testing.T) {
	f := newSnapshotFixture(t)
	service, err := NewService(f.source, f.mods, &snapshotCoordinator{source: f.source})
	if err != nil {
		t.Fatal(err)
	}
	publisher := &modConfigurationPublisherFixture{}
	if err := service.ConfigureConfigurationPublisher(publisher); err != nil {
		t.Fatal(err)
	}
	enabled, disabled := true, false
	for _, tc := range []struct {
		world, mod string
		value      *bool
	}{
		{f.master.ID, "100", &disabled}, {f.caves.ID, "200", &enabled},
	} {
		file, err := service.ConfigurationFile(t.Context(), f.room.ID, tc.world)
		if err != nil {
			t.Fatal(err)
		}
		req := mods.ConfigurationFilePreviewRequest{Content: file.Content, ExpectedRevision: file.Revision,
			ExpectedTopologyRevision: file.TopologyRevision, EnabledOverrides: map[string]*bool{tc.mod: tc.value}}
		preview, err := service.PreviewConfigurationFile(t.Context(), f.room.ID, tc.world, req)
		if err != nil {
			t.Fatal(err)
		}
		if preview.Revision != file.Revision || preview.NextRevision == file.Revision ||
			len(preview.Changes) != 1 || preview.Changes[0].Operation != "enabled_changed" || preview.Changes[0].ModID != tc.mod ||
			preview.Changes[0].Enabled != *tc.value || len(publisher.writes) != 0 {
			t.Fatalf("unexpected preview %#v", preview)
		}
		bad := req
		bad.Content += "\n"
		if _, err := service.PreviewConfigurationFile(t.Context(), f.room.ID, tc.world, bad); !errors.Is(err, mods.ErrRevisionConflict) {
			t.Fatalf("changed source: %v", err)
		}
		bad = req
		bad.WorldIDs = []string{f.master.ID, f.caves.ID}
		if _, err := service.PreviewConfigurationFile(t.Context(), f.room.ID, tc.world, bad); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("cross-world edit: %v", err)
		}
		result, err := service.ApplyConfigurationFile(t.Context(), f.room.ID, tc.world, mods.ConfigurationFileApplyRequest{
			Content: preview.NormalizedContent, ExpectedRevision: file.Revision, ExpectedTopologyRevision: file.TopologyRevision,
			WorldIDs: []string{tc.world},
		})
		if err != nil || result.PublishedTargets != 1 || result.Revisions[tc.world] != preview.NextRevision ||
			len(publisher.writes) != 1 || string(publisher.writes[f.room.ID+"/"+tc.world]) != preview.NormalizedContent {
			t.Fatalf("unexpected apply result %+v: %v", result, err)
		}
		publisher.writes = nil
	}
}

func TestPreviewEnabledOverridesValidatesIDsAndPreservesOtherValues(t *testing.T) {
	text := `return { ["workshop-100"]={ enabled=true, configuration_options={ mode="easy" } }, custom={enabled=false, other={flag=true}}, spare={enabled=false} }`
	before, err := mods.InspectModOverride([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	content, after, _, err := mods.PreviewModOverrides(text, false, map[string]*bool{"100": &no, "local:custom": &yes})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before.ConfigurationRevisions, after.ConfigurationRevisions) || !strings.Contains(string(content), "flag") {
		t.Fatalf("discarded configuration: %s", content)
	}
	changes := mods.DiffModOverridesAcrossWorlds(map[string]mods.OverrideSnapshot{"world": before}, []string{"world"}, after)
	if len(changes) != 2 || changes[0].Enabled || !changes[1].Enabled {
		t.Fatalf("unexpected changes: %+v", changes)
	}
	oversized := make(map[string]*bool)
	for i := 0; i < 513; i++ {
		oversized[strconv.Itoa(i)] = &no
	}
	for _, patch := range []map[string]*bool{{}, oversized, {"custom": &yes}, {"local:../x": &yes}, {"100": nil}, {"300": &yes}} {
		if _, _, _, err := mods.PreviewModOverrides(text, false, patch); err == nil {
			t.Fatalf("accepted %+v", patch)
		}
	}
}
