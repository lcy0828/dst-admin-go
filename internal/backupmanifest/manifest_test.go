package backupmanifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func envelope(t *testing.T, set string) ([]byte, string) {
	t.Helper()
	var canonical bytes.Buffer
	if err := json.Indent(&canonical, []byte(set), "", "  "); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(canonical.Bytes()))
	raw, err := json.MarshalIndent(map[string]any{"sha256": digest, "set": json.RawMessage(set)}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return raw, digest
}

func TestVerifyPreservesOriginalManifestFields(t *testing.T) {
	// The first format predates contentKind, restorable and barrier metadata.
	// Hash its own JSON, including fields this version need not interpret.
	const base = `{"id":"set","roomId":"room","manifestVersion":1,"status":"verified","parts":[%s],"extra":{"foo":true}}`
	part := fmt.Sprintf(`{"id":"a","setId":"set","roomId":"room","worldId":"master","shard":"Master","fileName":"a.zip","status":"verified","size":18,"sha256":"%s"}`, strings.Repeat("a", 64))
	raw, digest := envelope(t, fmt.Sprintf(base, part))
	m, err := Verify(raw, digest)
	if err != nil || m.ID != "set" || len(m.Parts) != 1 || m.Parts[0].Shard != "Master" {
		t.Fatalf("legacy set rejected: %+v / %v", m, err)
	}
	if _, err = Verify(bytes.Replace(raw, []byte("true"), []byte("false"), 1), digest); !errors.Is(err, ErrInvalid) {
		t.Fatal("unrecognized metadata dropped before checksum comparison")
	}
	if _, err = Verify(raw, strings.Repeat("a", 64)); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted manifest inconsistent with stored checksum")
	}
	for _, invalid := range []string{
		part + "," + part,
		part + "," + strings.ReplaceAll(part, "master", "caves"),
		strings.Replace(part, `"setId":"set"`, `"setId":"other"`, 1),
		strings.Replace(part, "a.zip", "different.zip", 1),
		strings.Replace(part, "verified", "staging", 1),
		strings.Replace(part, "18", "0", 1),
		"",
	} {
		data, checksum := envelope(t, fmt.Sprintf(base, invalid))
		if _, err := Verify(data, checksum); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted inconsistent part list: %s", invalid)
		}
	}
}
