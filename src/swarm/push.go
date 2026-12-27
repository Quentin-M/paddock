package swarm

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// soloDetachAfter is how long a solo session may be closed before its uplink is dropped.
	soloDetachAfter = 24 * time.Hour
	pushMaxMessages = 20
	pushMaxBody     = 4000
)

// DefaultPushKinds start a turn when an uplink sets no wake kinds. A message addressed to the queen
// always does.
var DefaultPushKinds = []string{"question", "handoff", "lock"}

var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)

// SoloRoom is the room of a session attached to a hub outside any swarm; "" for an invalid id. It
// uses the id's tail: UUIDv7 ids start with their timestamp.
func SoloRoom(session string) string {
	if !sessionIDRe.MatchString(session) {
		return ""
	}
	return "solo-" + session[len(session)-8:]
}

// SessionUplinks are the active uplinks whose peer messages belong to one agent session.
func (s *Store) SessionUplinks(ctx context.Context, session string) ([]Uplink, error) {
	if !sessionIDRe.MatchString(session) {
		return nil, nil
	}
	return queryUplinksTx(ctx, s.db, `WHERE active = 1 AND session_id = ? ORDER BY local_room ASC, hub ASC`, session)
}

// BindUplink moves an uplink's messages to another session, as when a coordinator restarts.
func (s *Store) BindUplink(ctx context.Context, localRoom, hub, session string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE uplinks SET session_id = ? WHERE local_room = ? AND hub = ?`, session, localRoom, hub)
	return err
}

type hubRead struct {
	hub, room, consumer string
	lastID              int64
}

// unreadUplinks returns the peer messages that wake the uplinks' agents, and the cursors to advance
// once they are delivered. Messages that do not wake stay unread and come with the next that does.
func (s *Store) unreadUplinks(ctx context.Context, uplinks []Uplink, defaultKinds []string) (msgs []HubMessage, reads []hubRead, err error) {
	for _, u := range uplinks {
		kinds := u.WakeKinds
		if len(kinds) == 0 {
			kinds = defaultKinds
		}
		for _, room := range u.WatchRooms {
			got, wake, lastID, err := s.fetchUnreadHub(ctx, u.Hub, room, hubConsumer(u), u.QueenID, kinds)
			if err != nil {
				return nil, nil, err
			}
			if wake {
				msgs = append(msgs, got...)
				reads = append(reads, hubRead{u.Hub, room, hubConsumer(u), lastID})
			}
		}
	}
	return msgs, reads, nil
}

func hubConsumer(u Uplink) string { return u.LocalRoom + ":" + u.Agent }

func (s *Store) markHubRead(ctx context.Context, reads []hubRead) error {
	for _, r := range reads {
		if err := s.SetHubCursor(ctx, r.hub, r.room, r.consumer, r.lastID); err != nil {
			return err
		}
	}
	return nil
}

// SkipHubHistory marks what the hub rooms already hold as read, so an agent that attaches gets only
// what peers post from then on.
func (s *Store) SkipHubHistory(ctx context.Context, client *OvermindClient, u Uplink) error {
	for _, room := range u.WatchRooms {
		last, err := client.TailMessages(ctx, room, 1)
		if err != nil {
			return err
		}
		if len(last) == 0 {
			continue
		}
		if err := s.SetHubCursor(ctx, u.Hub, room, hubConsumer(u), last[len(last)-1].ID); err != nil {
			return err
		}
	}
	return nil
}

// PushHub hands a session its waking peer messages until ctx ends or the session has no uplink left;
// with once set it returns after the first batch. A batch counts as read when emit succeeds.
func (s *Store) PushHub(ctx context.Context, session string, once bool, emit func([]HubMessage) error) (delivered bool, err error) {
	defer func() {
		if ctx.Err() != nil {
			err = nil
		}
	}()
	var lastBeat time.Time
	for {
		uplinks, err := s.SessionUplinks(ctx, session)
		if err != nil || len(uplinks) == 0 {
			return delivered, err
		}
		if s.now().Sub(lastBeat) >= uplinkHBInterval {
			for _, u := range uplinks {
				if err := s.TouchPresence(ctx, u.LocalRoom, u.Agent); err != nil {
					return delivered, err
				}
			}
			lastBeat = s.now()
		}
		msgs, reads, err := s.unreadUplinks(ctx, uplinks, DefaultPushKinds)
		if err != nil {
			return delivered, err
		}
		if len(msgs) > 0 {
			if err := emit(msgs); err != nil {
				return delivered, err
			}
			delivered = true
			if err := s.markHubRead(ctx, reads); err != nil || once {
				return delivered, err
			}
		}
		select {
		case <-ctx.Done():
			return delivered, nil
		case <-time.After(5 * s.pollInterval):
		}
	}
}

// FormatPush frames a batch for a model's context, bounded in count and size: peers write it.
func FormatPush(msgs []HubMessage) string {
	var b strings.Builder
	b.WriteString(UntrustedPeerNotice + "\n")
	if n := len(msgs) - pushMaxMessages; n > 0 {
		fmt.Fprintf(&b, "%d older messages left out; read them with `paddock swarm tail --room @<hub>/<room>`.\n", n)
		msgs = msgs[n:]
	}
	for _, m := range msgs {
		if len(m.Body) > pushMaxBody {
			cut := pushMaxBody
			for cut > 0 && !utf8.RuneStart(m.Body[cut]) {
				cut--
			}
			m.Body = m.Body[:cut] + " …[clipped; `paddock swarm tail` has the rest]"
		}
		b.WriteString(FormatHubMessage(m))
	}
	return b.String()
}
