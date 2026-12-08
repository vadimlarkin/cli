package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/peers"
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
			return &tg.MessagesDialogs{}, nil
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

func TestDialogMetadataEmptySliceCannotProveEitherFolder(t *testing.T) {
	api := newFuncAPI(t, func(request bin.Encoder) (bin.Encoder, error) {
		if _, ok := request.(*tg.MessagesGetPinnedDialogsRequest); ok {
			return &tg.MessagesPeerDialogs{}, nil
		}
		return &tg.MessagesDialogsSlice{Count: 367}, nil
	})
	for _, folder := range []int{0, 1} {
		result := scanDialogMetadata(context.Background(), api, peers.Options{}.Build(api), folder, "fixture", nil)
		if result.Proof != dialogMetadataProof || result.Status != "partial" ||
			result.Reason != "terminal_unconfirmed" || result.Next != "" {
			t.Fatalf("folder %d: %+v", folder, result)
		}
	}
}

func TestDialogMetadataResumeRejectsUnchangedTimeBudget(t *testing.T) {
	api := newFuncAPI(t, func(bin.Encoder) (bin.Encoder, error) {
		return nil, context.DeadlineExceeded
	})
	resume := &dialogResume{Account: "fixture", Folder: 1, ID: 7, Date: 100, Peer: dialogMetadata{"user", 42}}
	result := scanDialogMetadata(context.Background(), api, peers.Options{}.Build(api), 1, "fixture", resume)
	if result.Status != "partial" || result.Reason != "cursor_not_advanced" || result.Next != "" {
		t.Fatalf("unchanged resume: %+v", result)
	}
}

func TestDialogMetadataWrongFolderIsNeverComplete(t *testing.T) {
	dialog := &tg.Dialog{Peer: &tg.PeerUser{UserID: 42}}
	dialog.SetFolderID(1)
	api := newFuncAPI(t, func(bin.Encoder) (bin.Encoder, error) {
		return &tg.MessagesDialogs{Dialogs: []tg.DialogClass{dialog}}, nil
	})
	result, err := fetchDialogMetadataPage(context.Background(), api, 0, 10, nil)
	if err != nil || result.End || result.Unsupported != 1 || result.Partial != "unsupported_dialog" {
		t.Fatalf("wrong folder: %+v, %v", result, err)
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
	result := scanDialogMetadata(context.Background(), api, peers.Options{}.Build(api), 1, "fixture", nil)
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
			return &tg.MessagesDialogs{}, nil
		}
		requests++
		p := &tg.PeerUser{UserID: int64(requests)}
		return &tg.MessagesDialogsSlice{
			Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: p, TopMessage: requests}},
			Messages: []tg.MessageClass{&tg.Message{PeerID: p, ID: requests, Date: 100}},
		}, nil
	})
	result := scanDialogMetadata(context.Background(), api, peers.Options{}.Build(api), 1, "fixture", nil)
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
	result := scanDialogMetadata(context.Background(), api, peers.Options{}.Build(api), 0, "fixture", nil)
	if result.Status != "complete" || result.Unsupported != 0 || len(result.Dialogs) != 3 {
		t.Fatalf("ordinary scan: %+v", result)
	}
}

func TestDialogMetadataScanOrdinaryAndArchiveAtReceiptScale(t *testing.T) {
	for _, scope := range []struct {
		folder, count, pageSize int
	}{
		{0, 345, 100},
		{1, 22, 11},
	} {
		pages := 0
		api := newFuncAPI(t, func(request bin.Encoder) (bin.Encoder, error) {
			switch req := request.(type) {
			case *tg.MessagesGetPinnedDialogsRequest:
				if req.FolderID != scope.folder {
					t.Fatalf("pinned request in folder %d", req.FolderID)
				}
				return &tg.MessagesPeerDialogs{}, nil
			case *tg.MessagesGetDialogsRequest:
				folder, present := req.GetFolderID()
				if !present || folder != scope.folder || !req.ExcludePinned || req.OffsetID != pages*scope.pageSize {
					t.Fatalf("invalid folder continuation: %+v", req)
				}
				pages++
				var rows []tg.DialogClass
				var messages []tg.MessageClass
				var chats []tg.ChatClass
				for id := req.OffsetID + 1; id <= min(scope.count, req.OffsetID+scope.pageSize); id++ {
					key := &tg.PeerChannel{ChannelID: int64(id)}
					d := &tg.Dialog{Peer: key, TopMessage: id}
					d.SetFolderID(folder)
					rows = append(rows, d)
					channel := &tg.Channel{ID: int64(id), Photo: &tg.ChatPhotoEmpty{}}
					channel.SetAccessHash(int64(id + 1000))
					chats = append(chats, channel)
					messages = append(messages, &tg.Message{PeerID: key, ID: id, Date: 100})
				}
				if pages*scope.pageSize >= scope.count {
					return &tg.MessagesDialogs{Dialogs: rows, Messages: messages, Chats: chats}, nil
				}
				return &tg.MessagesDialogsSlice{Count: scope.count, Dialogs: rows, Messages: messages, Chats: chats}, nil
			default:
				t.Fatalf("unexpected request: %T", request)
				return nil, nil
			}
		})
		a := &app{configPath: filepath.Join(t.TempDir(), "config.yaml"), active: &accountState{
			label: "fixture",
			acc:   Account{AppID: 12345},
		}}
		result := a.readDialogMetadata(context.Background(), api, scope.folder, "fixture", nil)
		if result.Status != "complete" || result.Proof != dialogMetadataProof ||
			len(result.Dialogs) != scope.count || pages < 2 {
			t.Fatalf("folder %d: status=%q reason=%q seen=%d requests=%d",
				scope.folder, result.Status, result.Reason, len(result.Dialogs), pages)
		}
		m, err := a.manager(api)
		if err != nil {
			t.Fatal(err)
		}
		for id := 1; id <= scope.count; id++ {
			if kind, found := m.store.Kind(int64(id)); !found || kind != "channel" {
				t.Fatalf("missing cached channel %d in folder %d", id, scope.folder)
			}
		}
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
	one := scanDialogMetadata(context.Background(), api, peers.Options{}.Build(api), 1, "fixture", nil)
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
	two := scanDialogMetadata(context.Background(), api, peers.Options{}.Build(api), 1, "fixture", state)
	if pins != 1 || two.Status != "complete" || two.Next != "" || len(two.Dialogs) != 1 || two.Dialogs[0].ID != 43 {
		t.Fatalf("second scan: %+v, pinned requests: %d", two, pins)
	}
}
