package herdr

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestClientRPCAndEventsLost(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "herdr.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req struct {
					ID     string `json:"id"`
					Method string `json:"method"`
				}
				_ = json.Unmarshal(line, &req)
				switch req.Method {
				case "ping":
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"type":"pong"}}` + "\n"))
				case "session.snapshot":
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"type":"snapshot","snapshot":{"focused_tab_id":"w1:t1","panes":[{"pane_id":"w1:p1","agent":"claude","agent_status":"working"}]}}}` + "\n"))
				case "plugin.pane.open":
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","error":{"code":"ui_busy","message":"copy mode active"}}` + "\n"))
				case "events.subscribe":
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"type":"subscription_started"}}` + "\n"))
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","event":{"type":"pane.agent_detected","pane_id":"w1:p2","agent":"pi"}}` + "\n"))
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","error":{"code":"events_lost","message":"overrun"}}` + "\n"))
				}
			}(conn)
		}
	}()

	client := NewClient(sock)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := client.Ping(ctx); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	snap, err := client.SessionSnapshot(ctx)
	if err != nil || len(snap.Panes) != 1 || snap.Panes[0].PaneID != "w1:p1" {
		t.Fatalf("unexpected snapshot: %+v err=%v", snap, err)
	}

	_, err = client.PluginPaneOpen(ctx, PluginPaneOpenParams{PluginID: "herdr-plugin-quota", Entrypoint: "popup"})
	if !IsUIBusy(err) {
		t.Fatalf("expected IsUIBusy, got %v", err)
	}

	stream, err := client.Subscribe(ctx, []Subscription{{Type: "pane.agent_detected"}})
	if err != nil {
		t.Fatalf("Subscribe failed: %v", err)
	}
	defer stream.Close()

	ev, err := stream.Next(ctx)
	if err != nil || ev.Type != "pane.agent_detected" || ev.PaneID != "w1:p2" {
		t.Fatalf("unexpected event: %+v err=%v", ev, err)
	}
	_, err = stream.Next(ctx)
	if !IsEventsLost(err) {
		t.Fatalf("expected IsEventsLost, got %v", err)
	}
}
