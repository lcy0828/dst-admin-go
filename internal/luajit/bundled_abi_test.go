package luajit

import (
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"
)

// Check the shipped binaries on every CI platform. An Ubuntu-built dependency
// or an executable stack must not silently break the Debian 12 Runtime/Agent.
func TestBundledLinuxABIBaseline(t *testing.T) {
	packages, err := bundledPackages()
	if err != nil || len(packages) == 0 {
		t.Fatalf("bundled packages: %v", err)
	}
	for _, pkg := range packages {
		t.Run(pkg.File, func(t *testing.T) {
			data, err := bundled.ReadFile("packages/" + pkg.File)
			if err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(t.TempDir(), "package.zip")
			if err := os.WriteFile(archive, data, 0600); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			if _, err := unpack(context.Background(), archive, root); err != nil {
				t.Fatal(err)
			}
			checkBuildSource(t, root, pkg)
			if pkg.Release.Channel == "preview" {
				checkNetworkPluginWorldGen(t, root)
			}
			count := 0
			err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() || !strings.Contains(entry.Name(), ".so") {
					return err
				}
				file, err := elf.Open(path)
				if err != nil {
					return err
				}
				defer file.Close()
				count++
				name, _ := filepath.Rel(root, path)
				if file.Class != elf.ELFCLASS64 || file.Machine != elf.EM_X86_64 || file.Type != elf.ET_DYN {
					t.Errorf("%s is not a Linux x64 shared library", name)
				}
				for _, program := range file.Progs {
					if program.Type == elf.PT_GNU_STACK && program.Flags&elf.PF_X != 0 {
						t.Errorf("%s requires an executable stack", name)
					}
				}
				symbols, err := file.ImportedSymbols()
				if err != nil {
					return err
				}
				for _, symbol := range symbols {
					for prefix, maximum := range map[string]string{
						"GLIBC_": "2.36", "GLIBCXX_": "3.4.30", "CXXABI_1.": "3.13",
					} {
						if strings.HasPrefix(symbol.Version, prefix) && !abiAtMost(strings.TrimPrefix(symbol.Version, prefix), maximum) {
							t.Errorf("%s requires %s (%s), newer than Debian 12", name, symbol.Version, symbol.Name)
						}
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if count == 0 {
				t.Fatal("bundle contains no shared libraries")
			}
		})
	}
}

// Run only the bundled network plugin, with the strict globals that DST uses
// before TheNet exists. The same entry must still work in a running world.
func checkNetworkPluginWorldGen(t *testing.T, root string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	state := lua.NewState(lua.Options{SkipOpenLibs: true})
	defer state.Close()
	state.SetContext(ctx)
	lua.OpenBase(state)
	entry, err := state.LoadFile(filepath.Join(root, "plugins", "plugin_network_stats", "modmain.lua"))
	if err != nil {
		t.Fatal(err)
	}
	state.SetGlobal("plugin", entry)
	if err := state.DoString(`
local globals = setmetatable({}, {__index = function(_, name) error("undeclared: " .. name) end})
local env = {GLOBAL=globals, rawget=rawget, type=type, getmetatable=getmetatable}
setfenv(plugin, setmetatable(env, {__index=globals}))
local ctx = {services={get=function(_, name)
    assert(name == "DS_LUAJIT_net_client_ping")
    return function(id) return id == "fixture" and 35 or -1 end
end}}
plugin(ctx)
assert(rawget(globals, "TheNet") == nil)
local net = setmetatable({}, {__index={}})
rawset(globals, "TheNet", net)
plugin(ctx)
assert(net:GetClientPing("fixture") == 35)
assert(net:GetClientPing("unknown") == -1)
assert(net:GetClientPing(nil) == -1)
`); err != nil {
		t.Fatal(err)
	}
}

// A preview and a stable package may be built from different upstream trees
// even if they eventually carry the same version number.
func checkBuildSource(t *testing.T, root string, pkg bundledPackage) {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	recipe := filepath.Join("..", "..", "deploy", "luajit")
	pins := recipe
	if pkg.Release.Channel == "preview" {
		pins = filepath.Join(recipe, "preview")
	}
	var source struct {
		Commit, UpstreamTag, Revision, Version, LuajitCommit, VcpkgCommit, FridaCommit, FridaDevkitSHA256 string
	}
	var build struct {
		UpstreamCommit, UpstreamTag, Revision, Version, LuajitCommit, VcpkgCommit, FridaCommit, FridaDevkitSHA256 string
		Distribution                                                                                              string
		Patches                                                                                                   map[string]string
	}
	if err := json.Unmarshal(read(filepath.Join(pins, "source.json")), &source); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(read(filepath.Join(root, "dst_admin_build.json")), &build); err != nil {
		t.Fatal(err)
	}
	if source.Commit != build.UpstreamCommit || source.UpstreamTag != build.UpstreamTag ||
		source.LuajitCommit != build.LuajitCommit || source.VcpkgCommit != build.VcpkgCommit ||
		source.FridaCommit != build.FridaCommit || source.FridaDevkitSHA256 != build.FridaDevkitSHA256 ||
		source.Version != build.Version || build.Version != pkg.Release.Version ||
		source.Revision != build.Revision || build.Revision != pkg.Release.Revision ||
		build.Distribution != pkg.Release.Channel ||
		(strings.HasPrefix(build.UpstreamTag, "preview-") != (pkg.Release.Channel == "preview")) {
		t.Fatalf("source, build and release metadata disagree for %s", pkg.File)
	}
	for _, file := range []string{filepath.Join(pins, "debian12.patch"), filepath.Join(recipe, "luajit-source-date.patch")} {
		if build.Patches[filepath.Base(file)] != fmt.Sprintf("%x", sha256.Sum256(read(file))) {
			t.Errorf("rebuild %s with %s", pkg.File, file)
		}
	}
}

func abiAtMost(version, maximum string) bool {
	parts, limit := strings.Split(version, "."), strings.Split(maximum, ".")
	for index := 0; index < len(parts) || index < len(limit); index++ {
		left, right := 0, 0
		var err error
		if index < len(parts) {
			left, err = strconv.Atoi(parts[index])
			if err != nil {
				return false
			}
		}
		if index < len(limit) {
			right, _ = strconv.Atoi(limit[index])
		}
		if left != right {
			return left < right
		}
	}
	return true
}
