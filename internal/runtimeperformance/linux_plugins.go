package runtimeperformance

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"dont/shared"
)

// 3.6 replaces the central Lua registry with per-package service manifests.
// Match the Linux loader's fixed core and JIT entry points. A stale init.lua
// must never stand in for a missing or corrupt manifest.
func ValidateLinuxPlugins(modRoot, version string) error {
	root, err := os.OpenRoot(modRoot)
	if err != nil {
		return err
	}
	defer root.Close()
	check := func(name string) error {
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxMetadataBytes {
			return fmt.Errorf("缺少或无法读取 %s", name)
		}
		return nil
	}
	for _, name := range []string{"modmain.lua", "inject_server_only_mod.lua"} {
		if err := check(name); err != nil {
			return err
		}
	}
	if !shared.LuaJITUsesPluginManifests(version) {
		return check("plugins/init.lua")
	}
	for _, name := range []string{"force_enable_mod.lua", "modworldgenmain.lua", "plugins/package_load.lua"} {
		if err := check(name); err != nil {
			return err
		}
	}
	for _, plugin := range []struct{ dir, id, kind, entry string }{
		{"plugin_core_vm", "core.vm", "native", "plugin_core_vm"},
		{"plugin_jit_runtime", "jit.runtime", "lua", "modmain.lua"},
		{"plugin_jit_tailcall", "jit.tailcall", "lua", "modmain.lua"},
	} {
		base := "plugins/" + plugin.dir + "/"
		if err := check(base + "modinfo.lua"); err != nil {
			return err
		}
		if plugin.kind == "lua" {
			if err := check(base + plugin.entry); err != nil {
				return err
			}
		}
		name := base + "plugin.json"
		if err := check(name); err != nil {
			return err
		}
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(file, maxMetadataBytes+1))
		file.Close()
		if err != nil || len(data) > maxMetadataBytes || !validPluginEntry(data, plugin.id, plugin.kind, plugin.entry) {
			return fmt.Errorf("插件入口无效：%s", name)
		}
	}
	return nil
}

func validPluginEntry(data []byte, id, kind, entry string) bool {
	// Upstream JSON names are case-sensitive. Read the exact keys and never
	// follow a path supplied by plugin.json or evaluate the Lua metadata.
	var manifest, face map[string]json.RawMessage
	var gotID, gotEntry string
	if !utf8.Valid(data) || json.Unmarshal(data, &manifest) != nil || json.Unmarshal(manifest["id"], &gotID) != nil || gotID != id ||
		json.Unmarshal(manifest[kind], &face) != nil || json.Unmarshal(face["entry"], &gotEntry) != nil || gotEntry != entry {
		return false
	}
	// Core registration checks its exported services against the manifest.
	// The JIT scripts publish and consume the tailcall metadata by this ID.
	requires, valid := serviceIDs(face["requires"])
	if !valid {
		return false
	}
	provides, valid := serviceIDs(face["provides"])
	if !valid || provides["vm.luajit"] || provides["io2"] {
		return false
	}
	const metadata = "jit.tailcall.mod_metadata"
	switch id {
	case "core.vm":
		return manifest["lua"] == nil && face["enabled_by"] == nil &&
			provides["ds_core_vm_get_game_lua_context"] && provides["ds_register_lua_event_listener"]
	case "jit.runtime":
		return manifest["native"] == nil && requires["vm.luajit"] && requires[metadata]
	case "jit.tailcall":
		return manifest["native"] == nil && requires["vm.luajit"] && provides[metadata]
	}
	return false
}

// Upstream accepts both service names and objects with an id. Allow additional
// services without pinning the complete upstream metadata or declaration order.
func serviceIDs(data json.RawMessage) (map[string]bool, bool) {
	if data == nil {
		return nil, true
	}
	var rows []json.RawMessage
	if json.Unmarshal(data, &rows) != nil || rows == nil {
		return nil, false
	}
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		var name string
		if json.Unmarshal(row, &name) != nil {
			var object map[string]json.RawMessage
			if json.Unmarshal(row, &object) != nil || json.Unmarshal(object["id"], &name) != nil {
				return nil, false
			}
		}
		if name == "" || len(name) > 96 || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\:") || seen[name] {
			return nil, false
		}
		for _, c := range name {
			if c <= 0x20 || c == 0x7f {
				return nil, false
			}
		}
		seen[name] = true
	}
	return seen, true
}
