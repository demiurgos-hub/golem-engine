package golemclient

import (
	"context"
	"testing"
	"time"
)

type disconnectingManager struct {
	*recordingEntities
	client  *GameClient
	active  bool
	cleared chan bool
}

func (m *disconnectingManager) ApplyUpdate(any) {
	m.active = true
	m.client.Disconnect()
	m.active = false
}
func (m *disconnectingManager) Clear() { m.cleared <- m.active }

func TestDisconnectFromUpdateDefersClear(t *testing.T) {
	ch := &fakeChannel{connected: true}
	mgr := &disconnectingManager{recordingEntities: newRecordingEntities(), cleared: make(chan bool, 1)}
	mgr.client = NewGameClient(GameClientOptions{
		EntityManager: mgr, DecodeEntity: func(data []byte) (any, error) { return data, nil },
		CreateChannel: func(context.Context, ConnectOptions) (ReliableMessageChannel, error) { return ch, nil },
	})
	if err := mgr.client.Connect(context.Background(), ConnectOptions{Transport: TransportWebSocket, URL: "ws://example"}); err != nil {
		t.Fatal(err)
	}
	ch.callbacks.onMessage(wrapServerField(serverMessageEntityField, []byte{1}))
	select {
	case busy := <-mgr.cleared:
		if busy {
			t.Fatal("cleared the manager inside ApplyUpdate")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("disconnect deadlocked or lost cleanup")
	}
}
