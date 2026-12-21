package main

import (
	"os"
	"testing"
)

func TestExample(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, name := range []string{"../other", ".", "/tmp/bad", "a/b", "-flag"} {
		if _, err := create(name); err == nil {
			t.Fatal(name)
		}
	}
	if _, err := create("demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("demo/answers/dev/D01.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := create("demo"); err == nil {
		t.Fatal("overwrote existing project")
	}
	if err := os.WriteFile("project.toml", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := create("nested"); err == nil {
		t.Fatal("nested project")
	}
}
