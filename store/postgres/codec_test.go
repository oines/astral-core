package postgres

import (
	"bytes"
	"os"
	"testing"
)

// The original file is an immutable dependency of a published SQLite
// migration. Generate from it so postgres does not import a SQLite driver.
func TestFrozenPayloadCodec(t *testing.T) {
	source, err := os.ReadFile("../sqlite/00012_codec.go")
	if err != nil {
		t.Fatal(err)
	}
	source = bytes.ReplaceAll(source, []byte("\r\n"), []byte("\n"))
	want := bytes.Replace(source, []byte("package sqlite"), []byte("// Code generated from ../sqlite/00012_codec.go. DO NOT EDIT.\npackage postgres"), 1)
	const path = "codec_generated.go"
	if os.Getenv("ASTRAL_GENERATE_POSTGRES_CODEC") == "1" {
		if err = os.WriteFile(path, want, 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(path)
	got = bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("run go generate ./store/postgres")
	}
}
