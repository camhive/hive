package video

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/camhive/hive/internal/video/enginetest"
)

// roleEnv makes this binary another process of a test; its MediaMTXConfig is
// in configEnv.
const (
	roleEnv   = "CAMHIVE_VIDEO_TEST"
	configEnv = "CAMHIVE_VIDEO_TEST_CONFIG"
	hiveRole  = "hive" // runs an engine until its input ends or it is killed
	oldRole   = "old"  // leaves an engine behind, as hives before #233 did
)

func TestMain(m *testing.M) {
	enginetest.Main()
	role := os.Getenv(roleEnv)
	if role == "" {
		os.Exit(m.Run())
	}
	var cfg MediaMTXConfig
	err := json.Unmarshal([]byte(os.Getenv(configEnv)), &cfg)
	if err == nil && role == hiveRole {
		err = beHive(cfg)
	} else if err == nil {
		err = leaveEngine(cfg)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func beHive(cfg MediaMTXConfig) error {
	m, err := NewMediaMTX(cfg)
	if err != nil {
		return err
	}
	if err := m.Start(context.Background()); err != nil {
		return err
	}
	fmt.Println(m.PID())
	_, _ = io.Copy(io.Discard, os.Stdin)
	return m.Stop()
}

func leaveEngine(cfg MediaMTXConfig) error {
	m, err := NewMediaMTX(cfg)
	if err != nil {
		return err
	}
	conf, _, err := m.writeConfig()
	if err != nil {
		return err
	}
	cmd := exec.Command(m.Binary, conf)
	cmd.Dir = filepath.Dir(conf)
	if err := cmd.Start(); err != nil {
		return err
	}
	fmt.Println(cmd.Process.Pid)
	return nil
}
