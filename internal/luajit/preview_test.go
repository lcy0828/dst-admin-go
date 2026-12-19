package luajit

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dont/shared"
)

func previewArchive(t *testing.T, change func(map[string][]byte)) []byte {
	t.Helper()
	return fixtureArchive(t, func(files map[string][]byte) {
		delete(files, "plugins/init.lua")
		files["modinfo.lua"] = []byte("version = '3.7.0'\n")
		files["dst_admin_build.json"] = []byte(`{"version":"3.7.0","revision":"1593577-debian12","distribution":"preview"}`)
		files["deps/liblua51DS_gengc.so"] = fixtureELF()
		files["modworldgenmain.lua"] = []byte("return {}")
		files["force_enable_mod.lua"] = []byte("return {}")
		files["plugins/package_load.lua"] = []byte("return {}")
		files["plugins/plugin_core_vm/plugin.json"] = []byte(`{"id":"core.vm","native":{"entry":"plugin_core_vm","provides":["ds_core_vm_get_game_lua_context","ds_register_lua_event_listener"]}}`)
		files["plugins/plugin_jit_runtime/plugin.json"] = []byte(`{"id":"jit.runtime","lua":{"entry":"modmain.lua","requires":["vm.luajit","jit.tailcall.mod_metadata"]}}`)
		files["plugins/plugin_jit_tailcall/plugin.json"] = []byte(`{"id":"jit.tailcall","lua":{"entry":"modmain.lua","requires":["vm.luajit"],"provides":["jit.tailcall.mod_metadata"]}}`)
		for _, name := range []string{"plugin_core_vm", "plugin_jit_runtime", "plugin_jit_tailcall"} {
			base := "plugins/" + name + "/"
			files[base+"modinfo.lua"] = []byte("version = '0.2.0'")
			if name != "plugin_core_vm" {
				files[base+"modmain.lua"] = []byte("return {}")
			}
		}
		if change != nil {
			change(files)
		}
	})
}

func TestPreviewLayoutsByVersion(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"3.6.0", "3.6.1", "3.7.0"} {
		t.Run(version, func(t *testing.T) {
			setVersion := func(files map[string][]byte) {
				files["modinfo.lua"] = []byte("version = '" + version + "'")
				delete(files, "dst_admin_build.json")
				if version == "3.6.0" && files["plugins/package_load.lua"] != nil {
					files["plugins/plugin_jit_runtime/plugin.json"] = []byte(`{"id":"jit.runtime","lua":{"entry":"modmain.lua","requires":[{"id":"jit.tailcall.mod_metadata"},"vm.luajit"]}}`)
				}
			}
			pkg := previewArchive(t, setVersion)
			if r, err := store.Save(t.Context(), bytes.NewReader(pkg), ""); err != nil || r.Version != version || r.Channel != "" {
				t.Fatalf("custom build rejected or mislabeled: %+v %v", r, err)
			}
			legacy := fixtureArchive(t, setVersion)
			if _, err := store.Save(t.Context(), bytes.NewReader(legacy), ""); !errors.Is(err, ErrInvalidPackage) {
				t.Fatalf("incomplete plugin layout accepted: %v", err)
			}
		})
	}
}

func cacheWithChannel(t *testing.T, store *Store, r shared.LuaJITRelease, channel string) {
	t.Helper()
	r.Channel = channel
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.root, r.ID+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestExternalBuildCannotClaimBundledChannel(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, channel := range []string{"compatibility", "preview", "upstream"} {
		pkg := previewArchive(t, func(files map[string][]byte) {
			files["modinfo.lua"] = []byte("version = '9.9.9'")
			files["dst_admin_build.json"] = []byte(`{"distribution":"` + channel + `","revision":"4aed5dc-debian12"}`)
		})
		r, err := store.Save(t.Context(), bytes.NewReader(pkg), "")
		if err != nil || r.Channel != "" {
			t.Fatalf("external build mislabeled: %+v %v", r, err)
		}
		cacheWithChannel(t, store, r, channel)
		if cached, err := store.EnsureAvailable(t.Context(), r.ID); err != nil || cached != r {
			t.Fatalf("stale cache channel trusted: %+v %v", cached, err)
		}
	}
	catalog, err := store.Available()
	if err != nil || len(catalog) < 5 || catalog[0].Channel != "upstream" || catalog[1].Channel != "compatibility" || catalog[1].Version == "9.9.9" {
		t.Fatalf("default release changed: %+v %v", catalog, err)
	}
}

func TestPreviewRejectsIncompletePluginTrees(t *testing.T) {
	const core = "plugins/plugin_core_vm/plugin.json"
	const jit = "plugins/plugin_jit_runtime/plugin.json"
	for _, tc := range []struct{ name, path, content string }{
		{"no force enable entry", "force_enable_mod.lua", ""},
		{"no worldgen entry", "modworldgenmain.lua", ""},
		{"no registry", "plugins/package_load.lua", ""},
		{"no core manifest", core, ""},
		{"no core metadata", "plugins/plugin_core_vm/modinfo.lua", ""},
		{"wrong core id", core, `{"id":"other","native":{"entry":"plugin_core_vm"}}`},
		{"wrong core entry", core, `{"id":"core.vm","native":{"entry":"../plugin_core_vm"}}`},
		{"case mismatch", core, `{"ID":"core.vm","native":{"entry":"plugin_core_vm"}}`},
		{"malformed", core, "{"},
		{"missing core service", core, `{"id":"core.vm","native":{"entry":"plugin_core_vm","provides":["ds_core_vm_get_game_lua_context"]}}`},
		{"missing runtime dependency", jit, `{"id":"jit.runtime","lua":{"entry":"modmain.lua","requires":["vm.luajit"]}}`},
		{"malformed dependencies", jit, `{"id":"jit.runtime","lua":{"entry":"modmain.lua","requires":"vm.luajit"}}`},
		{"malformed core dependencies", core, `{"id":"core.vm","native":{"entry":"plugin_core_vm","provides":["ds_core_vm_get_game_lua_context","ds_register_lua_event_listener"],"requires":null}}`},
		{"malformed runtime services", jit, `{"id":"jit.runtime","lua":{"entry":"modmain.lua","requires":["vm.luajit","jit.tailcall.mod_metadata"],"provides":{}}}`},
		{"reserved VM service", core, `{"id":"core.vm","native":{"entry":"plugin_core_vm","provides":["ds_core_vm_get_game_lua_context","ds_register_lua_event_listener","vm.luajit"]}}`},
		{"reserved IO service", jit, `{"id":"jit.runtime","lua":{"entry":"modmain.lua","requires":["vm.luajit","jit.tailcall.mod_metadata"],"provides":[{"id":"io2"}]}}`},
		{"invalid service id", jit, `{"id":"jit.runtime","lua":{"entry":"modmain.lua","requires":["vm.luajit","jit.tailcall.mod_metadata"],"provides":["../bad"]}}`},
		{"repeated dependency", jit, `{"id":"jit.runtime","lua":{"entry":"modmain.lua","requires":["vm.luajit","vm.luajit","jit.tailcall.mod_metadata"]}}`},
		{"no jit metadata", "plugins/plugin_jit_runtime/modinfo.lua", ""},
		{"no jit manifest", jit, ""},
		{"wrong jit entry", jit, `{"id":"jit.runtime","lua":{"entry":"../../modmain.lua"}}`},
		{"no jit lua", "plugins/plugin_jit_runtime/modmain.lua", ""},
		{"no tailcall manifest", "plugins/plugin_jit_tailcall/plugin.json", ""},
		{"no tailcall lua", "plugins/plugin_jit_tailcall/modmain.lua", ""},
		{"empty modmain", "modmain.lua", ""},
		{"wrong arena library", "deps/liblua51DS_gengc.so", "invalid"},
		{"oversized metadata", core, strings.Repeat(" ", 1<<20+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := previewArchive(t, func(files map[string][]byte) {
				// An old registry must not mask any of these failures.
				files["plugins/init.lua"] = []byte("return {}")
				files[tc.path] = []byte(tc.content)
				if tc.content == "" && tc.path != "modmain.lua" {
					delete(files, tc.path)
				}
			})
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = store.Save(t.Context(), bytes.NewReader(archive), ""); !errors.Is(err, ErrInvalidPackage) {
				t.Fatalf("invalid package accepted: %v", err)
			}
		})
	}
}

func TestPreviewCacheSelectionInstallAndRollback(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	old := fixtureArchive(t, func(files map[string][]byte) {
		files["modinfo.lua"] = []byte("version = '3.4.3'")
		files["dst_admin_build.json"] = []byte(`{"distribution":"compatibility","revision":"fixture"}`)
		files["plugins/plugin_manager/plugin_manager.so"] = fixtureELF()
	})
	stable, err := store.Save(ctx, bytes.NewReader(old), "")
	if err != nil {
		t.Fatal(err)
	}
	preview, err := store.Save(ctx, bytes.NewReader(previewArchive(t, nil)), "")
	if err != nil {
		t.Fatal(err)
	}
	if preview.Channel != "" || preview.Revision != "1593577-debian12" || stable.Channel != "" {
		t.Fatalf("wrong channels: %+v %+v", stable, preview)
	}
	store, err = NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := store.List()
	if err != nil || !slices.Equal(cached, []shared.LuaJITRelease{preview, stable}) {
		t.Fatalf("unexpected cache: %+v %v", cached, err)
	}
	options, binary := fixtureInstallation(t, true)
	mod := filepath.Join(options.ServerPath, "mods", "DontStarveLuaJIT2")
	install := func(release shared.LuaJITRelease, wantSuccess bool) {
		t.Helper()
		cached, err := store.EnsureAvailable(ctx, release.ID)
		if err != nil || cached != release {
			t.Fatalf("unexpected selection: %+v %v", cached, err)
		}
		path, err := store.Path(release.ID)
		if err != nil {
			t.Fatal(err)
		}
		report, err := Install(ctx, options, cached, path)
		if wantSuccess != (err == nil) || wantSuccess && (!report.CanEnable || report.PackageVersion != release.Version) {
			t.Fatalf("install %s: %+v %v", release.Version, report, err)
		}
	}
	checkTree := func(isPreview bool) {
		t.Helper()
		for name, want := range map[string]bool{
			"plugins/init.lua":                         !isPreview,
			"plugins/plugin_manager/plugin_manager.so": !isPreview,
			"plugins/plugin_core_vm/plugin.json":       isPreview,
			"plugins/plugin_jit_tailcall/modmain.lua":  isPreview,
			"plugins/plugin_jit_runtime/modmain.lua":   isPreview,
		} {
			if _, err := os.Stat(filepath.Join(mod, name)); (want && err != nil) || (!want && !os.IsNotExist(err)) {
				t.Fatalf("preview=%v: %s: %v", isPreview, name, err)
			}
		}
		original, err := os.ReadFile(binary + "_1")
		if err != nil || !bytes.Equal(original, fixtureELF()) {
			t.Fatal("lost original game binary")
		}
		launcher, err := os.ReadFile(binary)
		if err != nil || !bytes.Contains(launcher, []byte(`DS_LUAJIT_PLUGIN_DIR="$mod_root/plugins"`)) || !bytes.Contains(launcher, []byte(`LD_PRELOAD="$bin_dir/lib64/libInjector.so"`)) {
			t.Fatalf("unexpected launcher: %v", err)
		}
	}
	install(stable, true)
	checkTree(false)
	version := filepath.Join(options.ServerPath, "version.txt")
	if err = os.Remove(version); err != nil {
		t.Fatal(err)
	}
	install(preview, false) // fail the final inspection after publishing
	checkTree(false)
	if err = os.WriteFile(version, []byte("747465"), 0644); err != nil {
		t.Fatal(err)
	}
	install(preview, true)
	checkTree(true)
	if err = PreserveSteamLauncher(options, func() error { return os.WriteFile(binary, fixtureELF(), 0755) }); err != nil {
		t.Fatal(err)
	}
	checkTree(true)
	if report := options.Inspect(); !slices.Contains(report.SupportedModes, shared.RuntimePerformanceModeArenaGC) {
		t.Fatalf("valid arena VM missing: %+v", report)
	}
	if err = os.Remove(filepath.Join(mod, "plugins", "plugin_core_vm", "plugin.json")); err != nil {
		t.Fatal(err)
	}
	if report := options.Inspect(); report.CanEnable || !slices.Contains(report.Issues, "installation_incomplete") {
		t.Fatalf("broken installation still ready: %+v", report)
	}
	install(stable, true)
	checkTree(false)
}
