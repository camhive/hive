package main

import (
	"os"
	"testing"

	"github.com/camhive/hive/internal/video/enginetest"
)

// hiveEnv makes this binary the hive's own program for a test that starts and
// stops it from outside.
const hiveEnv = "CAMHIVE_TEST_IS_THE_HIVE"

func TestMain(m *testing.M) {
	enginetest.Main()
	if os.Getenv(hiveEnv) != "" {
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(apart(m))
}

// apart runs the tests with an updater directory of their own: a hive assembled
// here reads the journal in it, and this machine may have a real one.
func apart(m *testing.M) int {
	dir, err := os.MkdirTemp("", "updater-")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	_ = os.Setenv("CAMHIVE_UPDATER_DIR", dir)
	return m.Run()
}
