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
	os.Exit(m.Run())
}
