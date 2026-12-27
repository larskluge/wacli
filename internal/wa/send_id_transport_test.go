package wa_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/openclaw/wacli/internal/wa"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// A message whose answer was lost goes again under the ID its caller chose, and
// the send is on record under that ID before either attempt.
func TestChosenMessageIDIsRepeatedRealTransport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	sessionPath := filepath.Join(t.TempDir(), "session.db")
	wa.PairedSessionStoreAt(t, sessionPath)
	var recorded []string
	client, err := wa.New(wa.Options{StorePath: sessionPath, RecordSendIntent: func(_ context.Context, _ types.JID, id types.MessageID) error {
		recorded = append(recorded, id)
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	const id = "3EB00123456789ABCDEF01"
	sent := make(chan string, 4)
	attempts := 0
	_, disconnect := newTransportFixture(t).connect(t, ctx, wa.RawClient(client), func(peer *ownTransportNoise, node *waBinary.Node) error {
		if node.Tag != "message" {
			return nil
		}
		attempts++
		sent <- fmt.Sprint(node.Attrs["id"])
		if attempts == 1 {
			return nil
		}
		return peer.write(ctx, waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"id": node.Attrs["id"], "class": "message", "from": node.Attrs["to"], "t": time.Now().Unix()}})
	})
	defer disconnect()

	// A channel's message travels unencrypted, so this peer needs no devices.
	to := types.NewJID("120363000000000001", types.NewsletterServer)
	msg := &waE2E.Message{Conversation: proto.String("made up")}
	lost, giveUp := context.WithCancel(ctx)
	defer giveUp()
	result := make(chan error, 1)
	go func() { result <- client.SendProtoMessageWithID(lost, to, msg, id) }()
	first := <-sent
	giveUp()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("send without an answer = %v", err)
	}
	if err := client.SendProtoMessageWithID(ctx, to, msg, id); err != nil {
		t.Fatal(err)
	}
	if got := []string{first, <-sent}; !slices.Equal(got, []string{id, id}) || !slices.Equal(recorded, got) {
		t.Fatalf("sent %q, recorded %q, want %s twice in both", got, recorded, id)
	}
}
