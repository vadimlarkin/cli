package main

import (
	"context"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestDialogMetadataPageArchiveProgress(t *testing.T) {
	target := &tg.PeerUser{UserID: 42}
	api := newFuncAPI(t, func(request bin.Encoder) (bin.Encoder, error) {
		req := request.(*tg.MessagesGetDialogsRequest)
		folder, set := req.GetFolderID()
		if !set || folder != 1 || req.Limit != 10 {
			t.Fatalf("unexpected folder or page size: %v", req)
		}
		if req.OffsetID == 7 {
			if req.OffsetDate != 100 || !sameDialogOffset(req.OffsetPeer, &tg.InputPeerUser{UserID: 42}) {
				t.Fatalf("unexpected cursor: %v", req)
			}
			return &tg.MessagesDialogsSlice{}, nil
		}
		return &tg.MessagesDialogsSlice{
			Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: target, TopMessage: 7}},
			Messages: []tg.MessageClass{&tg.Message{PeerID: target, ID: 7, Date: 100, Message: "must not be returned"}},
		}, nil
	})
	first, err := fetchDialogMetadataPage(context.Background(), api, 1, 10, nil)
	if err != nil || first.End || first.Partial != "" || first.Next == nil ||
		len(first.Dialogs) != 1 || first.Dialogs[0] != (dialogMetadata{"user", 42}) {
		t.Fatalf("first page: %+v, %v", first, err)
	}
	end, err := fetchDialogMetadataPage(context.Background(), api, 1, 10, first.Next)
	if err != nil || !end.End || end.Next != nil || end.Partial != "" {
		t.Fatalf("last page: %+v, %v", end, err)
	}
}

func TestDialogMetadataPageRefusesRepeatedCursor(t *testing.T) {
	target := &tg.PeerChat{ChatID: 42}
	api := newFuncAPI(t, func(bin.Encoder) (bin.Encoder, error) {
		return &tg.MessagesDialogsSlice{
			Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: target, TopMessage: 7}},
			Messages: []tg.MessageClass{&tg.Message{PeerID: target, ID: 7, Date: 100}},
		}, nil
	})
	cursor := &dialogPageCursor{folder: 0, id: 7, date: 100, peer: &tg.InputPeerChat{ChatID: 42}}
	page, err := fetchDialogMetadataPage(context.Background(), api, 0, 10, cursor)
	if err != nil || page.End || page.Next != nil || page.Partial != "cursor_not_advanced" || len(page.Dialogs) != 0 {
		t.Fatalf("repeated page: %+v, %v", page, err)
	}
}

func TestDialogMetadataScanRejectsCursorCycle(t *testing.T) {
	target := &tg.PeerUser{UserID: 42}
	api := newFuncAPI(t, func(request bin.Encoder) (bin.Encoder, error) {
		if _, ok := request.(*tg.MessagesGetPinnedDialogsRequest); ok {
			return &tg.MessagesPeerDialogs{}, nil
		}
		id := 7
		if request.(*tg.MessagesGetDialogsRequest).OffsetID == 7 {
			id = 6
		}
		return &tg.MessagesDialogsSlice{
			Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: target, TopMessage: id}},
			Messages: []tg.MessageClass{&tg.Message{PeerID: target, ID: id, Date: 100}},
		}, nil
	})
	result := scanDialogMetadata(context.Background(), api, 1, "fixture", nil)
	if result.Status != "partial" || result.Reason != "cursor_not_advanced" || len(result.Dialogs) != 1 {
		t.Fatalf("cycled scan: %+v", result)
	}
}

func TestDialogMetadataScanContinuesPastTwentyPages(t *testing.T) {
	requests := 0
	api := newFuncAPI(t, func(request bin.Encoder) (bin.Encoder, error) {
		if _, ok := request.(*tg.MessagesGetPinnedDialogsRequest); ok {
			return &tg.MessagesPeerDialogs{}, nil
		}
		req := request.(*tg.MessagesGetDialogsRequest)
		if req.OffsetID != requests || !req.ExcludePinned {
			t.Fatalf("unexpected request at page %d: %+v", requests, req)
		}
		if requests == 24 {
			return &tg.MessagesDialogsSlice{}, nil
		}
		requests++
		p := &tg.PeerUser{UserID: int64(requests)}
		return &tg.MessagesDialogsSlice{
			Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: p, TopMessage: requests}},
			Messages: []tg.MessageClass{&tg.Message{PeerID: p, ID: requests, Date: 100}},
		}, nil
	})
	result := scanDialogMetadata(context.Background(), api, 1, "fixture", nil)
	if result.Status != "complete" || len(result.Dialogs) != 24 {
		t.Fatalf("long scan: %+v", result)
	}
}

func TestDialogMetadataScanArchiveMarkerAndPinned(t *testing.T) {
	marker := &tg.DialogFolder{Folder: tg.Folder{ID: 1}, Peer: &tg.PeerUser{UserID: 99}}
	pinned := &tg.Dialog{Peer: &tg.PeerUser{UserID: 42}, Pinned: true, TopMessage: 999}
	first := &tg.Dialog{Peer: &tg.PeerUser{UserID: 43}, TopMessage: 7}
	last := &tg.Dialog{Peer: &tg.PeerUser{UserID: 44}}
	api := newFuncAPI(t, func(request bin.Encoder) (bin.Encoder, error) {
		switch req := request.(type) {
		case *tg.MessagesGetPinnedDialogsRequest:
			return &tg.MessagesPeerDialogs{Dialogs: []tg.DialogClass{marker, pinned}}, nil
		case *tg.MessagesGetDialogsRequest:
			if !req.ExcludePinned {
				t.Fatal("pinned entries must not drive the offset")
			}
			if req.OffsetID == 0 {
				return &tg.MessagesDialogsSlice{
					Dialogs:  []tg.DialogClass{first, marker},
					Messages: []tg.MessageClass{&tg.Message{PeerID: first.Peer, ID: 7, Date: 100}},
				}, nil
			}
			if req.OffsetID != 7 {
				t.Fatalf("incorrect offset: %d", req.OffsetID)
			}
			return &tg.MessagesDialogs{Dialogs: []tg.DialogClass{last, marker}}, nil
		default:
			t.Fatalf("unexpected request: %T", request)
			return nil, nil
		}
	})
	result := scanDialogMetadata(context.Background(), api, 0, "fixture", nil)
	if result.Status != "complete" || result.Unsupported != 0 || len(result.Dialogs) != 3 {
		t.Fatalf("ordinary scan: %+v", result)
	}
}

func TestDialogMetadataScanResumesAfterTimeBudget(t *testing.T) {
	first := &tg.PeerUser{UserID: 42}
	later := &tg.PeerUser{UserID: 43}
	phase := 0
	pins := 0
	api := newFuncAPI(t, func(request bin.Encoder) (bin.Encoder, error) {
		if _, ok := request.(*tg.MessagesGetPinnedDialogsRequest); ok {
			pins++
			return &tg.MessagesPeerDialogs{}, nil
		}
		req := request.(*tg.MessagesGetDialogsRequest)
		if req.OffsetID == 0 && phase == 0 {
			return &tg.MessagesDialogsSlice{
				Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: first, TopMessage: 7}},
				Messages: []tg.MessageClass{&tg.Message{PeerID: first, ID: 7, Date: 100}},
			}, nil
		}
		if req.OffsetID != 7 || req.OffsetDate != 100 || !sameDialogOffset(req.OffsetPeer, &tg.InputPeerUser{UserID: 42}) {
			t.Fatalf("resume did not reuse cursor: %+v", req)
		}
		if phase == 0 {
			return nil, context.DeadlineExceeded
		}
		return &tg.MessagesDialogs{Dialogs: []tg.DialogClass{&tg.Dialog{Peer: later}}}, nil
	})
	one := scanDialogMetadata(context.Background(), api, 1, "fixture", nil)
	if one.Reason != "time_budget" || one.Next == "" || len(one.Dialogs) != 1 {
		t.Fatalf("first scan: %+v", one)
	}
	if _, err := parseDialogResume(one.Next, "wrong", 1); err == nil {
		t.Fatal("foreign account accepted")
	}
	if _, err := parseDialogResume(one.Next, "fixture", 0); err == nil {
		t.Fatal("foreign folder accepted")
	}
	state, err := parseDialogResume(one.Next, "fixture", 1)
	if err != nil {
		t.Fatal(err)
	}
	phase++
	two := scanDialogMetadata(context.Background(), api, 1, "fixture", state)
	if pins != 1 || two.Status != "complete" || two.Next != "" || len(two.Dialogs) != 1 || two.Dialogs[0].ID != 43 {
		t.Fatalf("second scan: %+v, pinned requests: %d", two, pins)
	}
}
