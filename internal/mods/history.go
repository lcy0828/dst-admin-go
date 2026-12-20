package mods

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	lua "github.com/yuin/gopher-lua"
)

// CompareOverrideDocuments reports changed option names, never their values.
// Preserve unnamed or unrecognized entries in the underlying source document.
func CompareOverrideDocuments(before, after []byte) (OverrideSnapshot, OverrideSnapshot, []ConfigurationFileModChange, error) {
	a, err := parseModOverrideContent(before, 0o640, len(before) > 0, "modoverrides.lua")
	if err != nil {
		return OverrideSnapshot{}, OverrideSnapshot{}, nil, err
	}
	b, err := parseModOverrideContent(after, 0o640, len(after) > 0, "modoverrides.lua")
	if err != nil {
		return OverrideSnapshot{}, OverrideSnapshot{}, nil, err
	}
	old, next := overrideSnapshot(a), overrideSnapshot(b)
	changes := DiffModOverridesAcrossWorlds(map[string]OverrideSnapshot{"world": old}, []string{"world"}, next)
	for i := range changes {
		ch := &changes[i]
		if ch.Operation != "enabled_changed" && ch.Operation != "options_changed" || old.ConfigurationRevisions[ch.ModID] == next.ConfigurationRevisions[ch.ModID] {
			continue
		}
		x, _ := a.mod(ch.ModID)
		y, _ := b.mod(ch.ModID)
		keys := map[string]string{}
		for _, entry := range []*luaNode{x, y} {
			options, ok := modConfiguration(entry)
			if !ok {
				continue
			}
			for _, field := range options.entries {
				if field.key == nil {
					continue
				}
				key := field.key.text
				if field.key.kind != lua.LTString || key == "" || utf8.RuneCountInString(key) > 80 || strings.IndexFunc(key, unicode.IsControl) >= 0 {
					continue
				}
				rev := modEntryRevision(field.value)
				if keys[key] == rev {
					delete(keys, key)
				} else {
					keys[key] = rev
				}
			}
		}
		for key := range keys {
			ch.ChangedKeys = append(ch.ChangedKeys, key)
		}
		sort.Strings(ch.ChangedKeys)
		if len(ch.ChangedKeys) > 20 {
			ch.ChangedKeys = ch.ChangedKeys[:20]
		}
	}
	return old, next, changes, nil
}
