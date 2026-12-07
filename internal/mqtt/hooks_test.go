package mqtt

import (
	"strings"
	"testing"

	"github.com/yoda-jm/vcontrold-go/internal/config"
	"github.com/yoda-jm/vcontrold-go/internal/viessmann"
)

func TestHookManager_Creation(t *testing.T) {
	cfg := &config.Config{
		MQTTBroker: "localhost",
		MQTTPort:   1883,
	}

	reader := &viessmann.Reader{}

	hm := NewHookManager(cfg, reader)
	if hm == nil {
		// t.Fatal, not t.Error: the assertions below dereference hm, so
		// carrying on after a nil would panic and hide the real failure.
		t.Fatal("Expected hook manager to be created")
	}

	if len(hm.hooks) != 0 {
		t.Errorf("Expected 0 hooks, got %d", len(hm.hooks))
	}
}

func TestHookManager_AddHook(t *testing.T) {
	cfg := &config.Config{}
	reader := &viessmann.Reader{}
	hm := NewHookManager(cfg, reader)

	hook := MQTTHook{
		Topic:       "test/topic",
		Description: "Test hook",
		Action: config.MQTTHookAction{
			Type: "set_temperature",
			Zone: "hotwater",
		},
		Enabled: true,
	}

	hm.AddHook(hook)

	if len(hm.hooks) != 1 {
		t.Errorf("Expected 1 hook, got %d", len(hm.hooks))
	}

	if hm.hooks[0].Topic != "test/topic" {
		t.Errorf("Expected topic 'test/topic', got '%s'", hm.hooks[0].Topic)
	}
}

func TestHookManager_GetStatus(t *testing.T) {
	cfg := &config.Config{}
	reader := &viessmann.Reader{}
	hm := NewHookManager(cfg, reader)

	// Add some test hooks
	hm.AddHook(MQTTHook{
		Topic:       "test/enabled",
		Description: "Enabled test hook",
		Enabled:     true,
		Action:      config.MQTTHookAction{Type: "set_temperature"},
	})

	hm.AddHook(MQTTHook{
		Topic:       "test/disabled",
		Description: "Disabled test hook",
		Enabled:     false,
		Action:      config.MQTTHookAction{Type: "set_mode"},
	})

	status := hm.GetStatus()

	if status["total_hooks"] != 2 {
		t.Errorf("Expected total_hooks=2, got %v", status["total_hooks"])
	}

	if status["enabled_hooks"] != 1 {
		t.Errorf("Expected enabled_hooks=1, got %v", status["enabled_hooks"])
	}

	if status["connected"] != false {
		t.Errorf("Expected connected=false, got %v", status["connected"])
	}
}

// The bounds of a write_address hook are in the payload's unit and must stop
// the write before the serial port is reached. The test reader has no serial
// port, so a value that passes the bounds fails later with "not supported".
func TestExecuteWriteAddress_Bounds(t *testing.T) {
	hm := NewHookManager(&config.Config{}, &viessmann.Reader{})
	lo, hi := 1.0, 2.0
	action := config.MQTTHookAction{
		Type:      "write_address",
		Address:   "0x3305",
		Transform: "multiply_10",
		MinValue:  &lo,
		MaxValue:  &hi,
	}

	for _, tc := range []struct {
		payload string
		refused string
	}{
		{"0.5", "below minimum"},
		{"2.5", "above maximum"},
		{"abc", "not a number"},
		// 1.5 is in range: refused only because there is no serial port.
		{"1.5", "not supported"},
	} {
		err := hm.executeWriteAddress(action, tc.payload)
		if err == nil || !strings.Contains(err.Error(), tc.refused) {
			t.Errorf("payload %q: got %v, want an error containing %q", tc.payload, err, tc.refused)
		}
	}
}
