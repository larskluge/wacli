package main

import (
	"context"
	"os"
	"sync"

	"go.mau.fi/whatsmeow/types"
)

// chatLanes lets the messages of one chat through one at a time, in the order
// they came, and those of different chats beside each other. The zero value is
// ready to use.
type chatLanes struct {
	mu    sync.Mutex
	lanes map[string]*chatLane
}

type chatLane struct {
	taken chan struct{}
	users int
}

// enter waits for the messages ahead in chat, until ctx ends. The chat "" has no
// lane and never waits.
func (l *chatLanes) enter(ctx context.Context, chat string) (leave func(), err error) {
	if chat == "" {
		return func() {}, nil
	}
	l.mu.Lock()
	lane := l.lanes[chat]
	if lane == nil {
		lane = &chatLane{taken: make(chan struct{}, 1)}
		if l.lanes == nil {
			l.lanes = map[string]*chatLane{}
		}
		l.lanes[chat] = lane
	}
	lane.users++
	l.mu.Unlock()

	forget := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if lane.users--; lane.users == 0 {
			delete(l.lanes, chat)
		}
	}
	select {
	case lane.taken <- struct{}{}:
		return func() { <-lane.taken; forget() }, nil
	case <-ctx.Done():
		forget()
		return nil, ctx.Err()
	}
}

// delegatedChat names the chat a request adds a message to: one name for the
// phone number and the LID the store knows to be the same person. What changes a
// message already there, a reaction or an edit, keeps no place among them and so
// has none.
func delegatedChat(ctx context.Context, a sendApp, req sendDelegateRequest) string {
	switch req.Kind {
	case sendStatusKind:
		return types.StatusBroadcastJID.String()
	case "text", privateReplyTextKind, "file", "voice", voiceMetadataKind, "sticker", "location", "contact", "poll", "button_list_select":
	default:
		return ""
	}
	to, err := resolveRecipient(a, req.To, recipientOptions{pick: req.Pick, asJSON: true})
	if err != nil {
		// The request itself ends in this error and answers it.
		return ""
	}
	return canonicalOutboundChat(ctx, a.WA(), to).String()
}

const (
	// maxSmallUploads and maxLargeUploads bound the uploads in flight, and with
	// them the disk their encrypted copies take. A file above the default size
	// cap can take an hour: such files have slots of their own, so they never
	// keep a photo waiting.
	maxSmallUploads = 4
	maxLargeUploads = 2
)

type uploadSlots struct{ small, large chan struct{} }

func newUploadSlots() *uploadSlots {
	return &uploadSlots{
		small: make(chan struct{}, maxSmallUploads),
		large: make(chan struct{}, maxLargeUploads),
	}
}

// take waits for a slot for the file at path, until ctx ends. A file it cannot
// read takes a small one: its upload fails by itself, and says why.
func (u *uploadSlots) take(ctx context.Context, path string) (release func(), err error) {
	slots := u.small
	if info, err := os.Stat(path); err == nil && info.Size() > maxSendFileSize {
		slots = u.large
	}
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
