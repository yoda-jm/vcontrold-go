package mqtt

import (
	"errors"
	"testing"
	"time"

	"github.com/yoda-jm/vcontrold-go/internal/config"
	"github.com/yoda-jm/vcontrold-go/internal/viessmann"
)

// memoryComm is a controller that holds what is written to it.
type memoryComm struct {
	*viessmann.MockSerialCommunicator
	refuse bool
}

func (m *memoryComm) WriteToDevice(address uint16, data []byte) error {
	if m.refuse {
		return errors.New("write rejected: status 0x05")
	}
	m.SetResponse(address, data)
	return nil
}

// A setpoint changed from Home Assistant must reach the state topic at once.
// Until the next poll, minutes later, the thermostat showed the old one.
func TestHookManager_PublishesTheSetpointAfterAWrite(t *testing.T) {
	const address, topic = 0x6300, "openv/getTempWWsoll"

	actions := map[string]config.MQTTHookAction{
		"write_address":   {Type: "write_address", Address: "0x6300"},
		"set_temperature": {Type: "set_temperature", Address: "0x6300"},
		"write_parameter": {Type: "write_parameter", Parameter: "WWsoll"},
		"set_mode":        {Type: "set_mode", Address: "0x6300"},
	}

	for name, action := range actions {
		for _, refuse := range []bool{false, true} {
			label := name + "/accepted"
			if refuse {
				label = name + "/refused"
			}
			t.Run(label, func(t *testing.T) {
				comm := &memoryComm{MockSerialCommunicator: viessmann.NewMockSerialCommunicator(), refuse: refuse}
				comm.SetResponse(address, []byte{50})
				readerConfig := viessmann.NewTestReaderConfig("mock-device")
				readerConfig.SerialComm = comm
				reader := viessmann.NewReaderWithDependencies(readerConfig)
				defer reader.Close()
				if err := reader.LoadDataPointsFromXML([]viessmann.AddressSpec{{Address: address, Size: 1, Name: "WWsoll"}}); err != nil {
					t.Fatal(err)
				}

				client := newFakeClient()
				client.setOpen(true)
				p := newReconnectPublisher(t, client)
				p.addressMap = map[uint16]string{address: "getTempWWsoll"}
				reader.AddCacheCallback(p.HandleCacheEvent)

				published := func(want string) bool {
					for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
						if got, _ := client.get(topic); got == want {
							return true
						}
					}
					return false
				}

				// The poll that precedes the change.
				reader.ReadParameter(reader.GetDataPoints()[0], 0)
				if !published("50") {
					got, _ := client.get(topic)
					t.Fatalf("initial setpoint not published, topic holds %q", got)
				}

				payload, want := "48", "48"
				if name == "set_mode" {
					payload, want = "auto", "2"
				}
				reads := comm.GetCallCount()
				err := NewHookManager(&config.Config{}, reader).executeAction(action, payload)

				if refuse {
					if err == nil {
						t.Fatal("a refused write was reported as a success")
					}
					if comm.GetCallCount() != reads {
						t.Error("a refused write was read back")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if !published(want) {
					got, _ := client.get(topic)
					t.Errorf("state topic holds %q after the write, want %q", got, want)
				}
			})
		}
	}
}
