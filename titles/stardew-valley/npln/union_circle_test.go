package npln

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	commonpb "github.com/openpak/npln/proto/common"
	gspb "github.com/openpak/npln/proto/gamesync/v1"
	"google.golang.org/grpc/metadata"
)

type circleStream struct {
	*fakeStream[gspb.KeepUserSessionResponse]
	in chan *gspb.KeepUserSessionRequest
}

func (s *circleStream) Recv() (*gspb.KeepUserSessionRequest, error) {
	select {
	case r := <-s.in:
		return r, nil
	case <-s.ctx.Done():
		return nil, io.EOF
	}
}

func TestUnionCircleDelivery(t *testing.T) {
	t.Setenv("NPLN_JWT_KEY", t.TempDir()+"/key")
	old := titleOptions
	defer func() { titleOptions = old }()
	titleOptions.UnionCircle = true
	const host = "host-session"
	const guest = "guest-session"
	const roster = "docs/__pgn/All/__pus"
	const box = "docs/__pgn/All/__stu/" + host
	g := newGamesync(newSessionServer())
	g.sess[host] = &gsSession{uid: "a", uss: host, gsid: "room", rank: 1}
	g.sess[guest] = &gsSession{uid: "b", uss: guest, gsid: "room", rank: 2}
	token := mintSessionToken("a", Tenant, "room", host, "", "{}", "{}")
	ctx, cancel := context.WithCancel(metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+token)))
	s := &circleStream{newFakeStream[gspb.KeepUserSessionResponse](ctx), make(chan *gspb.KeepUserSessionRequest, 8)}
	done := make(chan error, 1)
	go func() { done <- g.KeepUserSession(s) }()
	defer func() { cancel(); <-done }()
	watch := func(target *gspb.Target) {
		s.in <- &gspb.KeepUserSessionRequest{RequestType: &gspb.KeepUserSessionRequest_UpdateTarget{UpdateTarget: &gspb.UpdateTargetRequest{Target: target}}}
	}
	write := func(name string, fields *commonpb.MapValue) *gspb.WriteOperation {
		return &gspb.WriteOperation{OperationType: &gspb.WriteOperation_UpdateDocument{UpdateDocument: &gspb.UpdateDocumentRequest{Document: &gspb.Document{Name: name, Fields: fields}}}}
	}
	apply := func(ops ...*gspb.WriteOperation) {
		t.Helper()
		if _, err := g.WriteDocuments(ctx, &gspb.WriteDocumentsRequest{WriteOperations: ops}); err != nil {
			t.Fatal(err)
		}
	}
	apply(write(roster+"/"+host, userSessionFields(g.sess[host])), write(roster+"/"+guest, userSessionFields(g.sess[guest])))
	watch(&gspb.Target{Name: "roster", TargetType: &gspb.Target_Collection{Collection: &gspb.CollectionTarget{Collection: roster}}})
	watch(&gspb.Target{Name: "inbox", TargetType: &gspb.Target_Documents{Documents: &gspb.DocumentsTarget{Documents: []string{box}}}})
	waitFor(t, s.fakeStream, 7)
	// A single commit can contain several relay messages and a legitimate retry.
	var ops []*gspb.WriteOperation
	for _, v := range []string{"offer", "ack", "ack", "candidate"} {
		ops = append(ops, write(box, &commonpb.MapValue{Fields: map[string]*commonpb.Value{"pl": gsStr(v)}}))
	}
	ops = append(ops, &gspb.WriteOperation{OperationType: &gspb.WriteOperation_DeleteDocument{DeleteDocument: &gspb.DeleteDocumentRequest{Name: roster + "/" + guest}}})
	apply(ops...)
	waitFor(t, s.fakeStream, 12)
	// A new listing before the old stream closes must not resurrect the guest.
	watch(&gspb.Target{Name: "again", TargetType: &gspb.Target_Collection{Collection: &gspb.CollectionTarget{Collection: roster}}})
	deadline := time.After(2 * time.Second)
	for {
		got := s.got()
		end := got[len(got)-1].GetTargetChange()
		if end.GetTargetId() == "again" && end.GetTargetChangeType() == gspb.TargetChange_LISTED {
			break
		}
		select {
		case <-s.notify:
		case <-deadline:
			t.Fatal("second roster not listed")
		}
	}
	var messages []string
	var deleted int
	for _, resp := range s.got()[7:] {
		c := resp.GetDocumentChange()
		switch c.GetDocument().GetName() {
		case box:
			messages = append(messages, c.GetDocument().GetFields().GetFields()["pl"].GetStringValue())
		case roster + "/" + guest:
			if c.GetDocumentChangeType() != gspb.DocumentChange_DELETED {
				t.Error("guest reappeared after leaving")
			}
			deleted++
		}
	}
	if deleted != 1 || !slices.Equal(messages, []string{"offer", "ack", "ack", "candidate"}) {
		t.Fatalf("deletes=%d messages=%v", deleted, messages)
	}

	// Publish a new session for the returning player while the previous
	// transport is still winding down. Both targets must see only the new ID.
	next := &gsSession{uid: "b", uss: "returning-guest", gsid: "room", rank: 2}
	g.mu.Lock()
	delete(g.sess, guest)
	g.sess[next.uss] = next
	g.mu.Unlock()
	base := len(s.got())
	apply(write(roster+"/"+next.uss, userSessionFields(next)))
	got := waitFor(t, s.fakeStream, base+2)
	seen := map[string]bool{}
	for _, r := range got[base:] {
		c := r.GetDocumentChange()
		if c.GetDocument().GetName() != roster+"/"+next.uss || c.GetDocumentChangeType() != gspb.DocumentChange_UPDATED {
			t.Fatal("unexpected roster change during rejoin")
		}
		seen[c.GetTargetId()] = true
	}
	if !seen["roster"] || !seen["again"] {
		t.Fatal("missing rejoined guest")
	}
}

// A stalled player cannot block delivery to another connection or another room.
func TestWatchQueueIsolation(t *testing.T) {
	g := newGamesync(newSessionServer())
	subscribe := func(room string, size int) *watcher {
		w := &watcher{
			gsid: room, targets: map[string]*target{"t": {tid: "t", docs: []string{"doc"}}},
			events: make(chan watchEvent, size), overflow: make(chan struct{}, 1),
		}
		g.watchers[w] = struct{}{}
		return w
	}
	slow, fast, other := subscribe("room", 1), subscribe("room", 3), subscribe("other", 1)
	g.mu.Lock()
	for _, kind := range []string{"UPDATED", "DELETED", "UPDATED"} {
		g.deliver("room", "doc", kind, nil)
	}
	g.mu.Unlock()
	if len(slow.overflow) != 1 || len(fast.overflow) != 0 || len(other.events) != 0 || len(fast.events) != 3 {
		t.Fatal("queue overflow must be isolated to the slow subscriber")
	}
	for _, want := range []string{"UPDATED", "DELETED", "UPDATED"} {
		if got := (<-fast.events).kind; got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
}
