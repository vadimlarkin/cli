package main

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestDialogMetadataWarmsColdPeerCache(t *testing.T) {
	user := &tg.User{ID: 42}
	user.SetAccessHash(987)
	api := newFuncAPI(t, func(request bin.Encoder) (bin.Encoder, error) {
		switch request.(type) {
		case *tg.MessagesGetPinnedDialogsRequest:
			return &tg.MessagesPeerDialogs{}, nil
		case *tg.MessagesGetDialogsRequest:
			return &tg.MessagesDialogs{
				Dialogs: []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerUser{UserID: 42}}},
				Users:   []tg.UserClass{user},
			}, nil
		default:
			t.Fatalf("unexpected RPC: %T", request)
			return nil, nil
		}
	})
	dir := t.TempDir()
	a := &app{configPath: filepath.Join(dir, "config.yaml"), active: &accountState{
		label: "fixture",
		acc:   Account{AppID: 12345},
	}}
	result := a.readDialogMetadata(context.Background(), api, 0, "fixture", nil)
	if result.Status != "complete" || len(result.Dialogs) != 1 {
		t.Fatalf("ordinary scan: %+v", result)
	}
	cache := a.active.acc.peerCachePath(dir, a.active.label, kindUser)
	info, err := os.Stat(cache)
	if err != nil {
		t.Fatalf("stat cache after successful metadata scan: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("cache permissions = %o, want 0600", info.Mode().Perm())
	}
}

func TestDialogMetadataCachesPinnedOrdinaryAndResumedArchive(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	a := &app{configPath: filepath.Join(dir, "config.yaml"), active: &accountState{
		label: "fixture",
		acc:   Account{AppID: 12345},
	}}
	cache := a.active.acc.peerCachePath(dir, a.active.label, kindUser)
	pinned := &tg.User{ID: 42}
	pinned.SetAccessHash(987)
	channel := &tg.Channel{ID: 44, Photo: &tg.ChatPhotoEmpty{}}
	channel.SetAccessHash(654)
	minChannel := &tg.Channel{ID: 44, Min: true, Photo: &tg.ChatPhotoEmpty{}}
	minChannel.SetAccessHash(1)
	group := &tg.Chat{ID: 46, Photo: &tg.ChatPhotoEmpty{}}
	later := &tg.User{ID: 48}
	later.SetAccessHash(321)
	collision := &tg.Chat{ID: 44, Photo: &tg.ChatPhotoEmpty{}}
	readCache := func() []byte {
		t.Helper()
		raw, err := os.ReadFile(cache)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	assertCache := func(want map[string]int64) {
		t.Helper()
		var result struct {
			Peers map[string]int64 `json:"peers"`
		}
		if err := json.Unmarshal(readCache(), &result); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(result.Peers, want) {
			t.Fatalf("cached peers = %v, want %v", result.Peers, want)
		}
	}
	phase := 0
	pins := map[int]int{}
	pages := map[int]int{}
	api := newFuncAPI(t, func(request bin.Encoder) (bin.Encoder, error) {
		switch req := request.(type) {
		case *tg.MessagesGetPinnedDialogsRequest:
			pins[req.FolderID]++
			if req.FolderID == 0 {
				return &tg.MessagesPeerDialogs{
					Dialogs: []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerUser{UserID: 42}, Pinned: true}},
					Users:   []tg.UserClass{pinned},
				}, nil
			}
			return &tg.MessagesPeerDialogs{}, nil
		case *tg.MessagesGetDialogsRequest:
			folder, present := req.GetFolderID()
			if !present || !req.ExcludePinned {
				t.Fatalf("invalid dialog request: %+v", req)
			}
			pages[folder]++
			if folder == 0 && req.OffsetID == 0 {
				peer := &tg.PeerChannel{ChannelID: 44}
				return &tg.MessagesDialogs{
					Dialogs: []tg.DialogClass{&tg.Dialog{Peer: peer}},
					Chats:   []tg.ChatClass{channel},
					Messages: []tg.MessageClass{&tg.Message{
						ID: 1, PeerID: peer, Message: "SYNTHETIC_PREVIEW",
					}},
				}, nil
			}
			if folder == 1 && req.OffsetID == 0 {
				peer := &tg.PeerChat{ChatID: 46}
				return &tg.MessagesDialogsSlice{
					Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: peer, TopMessage: 7}},
					Messages: []tg.MessageClass{&tg.Message{PeerID: peer, ID: 7, Date: 100}},
					Chats:    []tg.ChatClass{group, minChannel},
				}, nil
			}
			if folder != 1 || req.OffsetID != 7 || req.OffsetDate != 100 ||
				!sameDialogOffset(req.OffsetPeer, &tg.InputPeerChat{ChatID: 46}) {
				t.Fatalf("invalid archive continuation: %+v", req)
			}
			if phase == 0 {
				return nil, context.DeadlineExceeded
			}
			return &tg.MessagesDialogs{
				Dialogs: []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerUser{UserID: 48}}},
				Users:   []tg.UserClass{later},
				Chats:   []tg.ChatClass{collision},
			}, nil
		default:
			t.Fatalf("unexpected RPC: %T", request)
			return nil, nil
		}
	})

	ordinary := a.readDialogMetadata(ctx, api, 0, "fixture", nil)
	if ordinary.Status != "complete" || len(ordinary.Dialogs) != 2 {
		t.Fatalf("ordinary scan: %+v", ordinary)
	}
	output, err := json.Marshal(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	const wantOutput = `{"dialogs":[{"type":"user","id":42},{"type":"channel","id":44}],"proof":"typed_dialogs_v1","status":"complete","unsupported":0}`
	if string(output) != wantOutput {
		t.Fatalf("unexpected wire output: %s", output)
	}
	assertCache(map[string]int64{"users_:42": 987, "channel_:44": 654})

	first := a.readDialogMetadata(ctx, api, 1, "fixture", nil)
	if first.Status != "partial" || first.Reason != "time_budget" || first.Next == "" || len(first.Dialogs) != 1 {
		t.Fatalf("archive scan before resume: %+v", first)
	}
	assertCache(map[string]int64{"users_:42": 987, "channel_:44": 654, "chats_:46": 0})

	resume, err := parseDialogResume(first.Next, "fixture", 1)
	if err != nil {
		t.Fatal(err)
	}
	phase++
	last := a.readDialogMetadata(ctx, api, 1, "fixture", resume)
	if last.Status != "complete" || last.Next != "" || len(last.Dialogs) != 1 || last.Dialogs[0].ID != 48 {
		t.Fatalf("archive scan after resume: %+v", last)
	}
	if pins[0] != 1 || pins[1] != 1 || pages[0] != 1 || pages[1] != 3 {
		t.Fatalf("unexpected RPC counts: pinned %v, pages %v", pins, pages)
	}
	assertCache(map[string]int64{"users_:42": 987, "channel_:44": 654, "chats_:46": 0, "users_:48": 321, "chats_:44": 0})
	t.Logf("synthetic cache fixture %s %s", filepath.Base(cache), readCache())
}

func TestDialogMetadataCacheErrorsStayPartial(t *testing.T) {
	for _, failure := range []string{"open", "write pinned", "write page"} {
		t.Run(failure, func(t *testing.T) {
			dir := t.TempDir()
			a := &app{configPath: filepath.Join(dir, "config.yaml"), active: &accountState{
				label: "fixture",
				acc:   Account{AppID: 12345},
			}}
			cache := a.active.acc.peerCachePath(dir, a.active.label, kindUser)
			if failure == "open" {
				if err := os.WriteFile(cache, []byte("invalid json"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			user := &tg.User{ID: 42}
			user.SetAccessHash(987)
			dialog := &tg.Dialog{Peer: &tg.PeerUser{UserID: 42}}
			api := newFuncAPI(t, func(request bin.Encoder) (bin.Encoder, error) {
				switch request.(type) {
				case *tg.MessagesGetPinnedDialogsRequest:
					if failure == "open" {
						t.Fatal("invalid cache must stop before any dialog RPC")
					}
					if failure == "write pinned" {
						if err := os.Mkdir(cache, 0o700); err != nil {
							t.Fatal(err)
						}
						return &tg.MessagesPeerDialogs{
							Users: []tg.UserClass{user}, Dialogs: []tg.DialogClass{dialog},
						}, nil
					}
					return &tg.MessagesPeerDialogs{}, nil
				case *tg.MessagesGetDialogsRequest:
					if failure != "write page" {
						t.Fatal("cache failure must stop before the ordinary page")
					}
					if err := os.Mkdir(cache, 0o700); err != nil {
						t.Fatal(err)
					}
					return &tg.MessagesDialogs{
						Users: []tg.UserClass{user}, Dialogs: []tg.DialogClass{dialog},
					}, nil
				default:
					t.Fatalf("unexpected RPC: %T", request)
					return nil, nil
				}
			})
			result := a.readDialogMetadata(context.Background(), api, 0, "fixture", nil)
			if result.Status != "partial" || result.Reason != "source_error" || result.Next != "" || len(result.Dialogs) != 0 {
				t.Fatalf("scan with cache failure: %+v", result)
			}
		})
	}
}
