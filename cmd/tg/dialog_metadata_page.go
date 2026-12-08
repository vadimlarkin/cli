package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/gotd/td/telegram/message/peer"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
)

type dialogMetadata struct {
	Type string `json:"type"`
	ID   int64  `json:"id"`
}

// dialogPageCursor is server-side state. Its peer must not be sent to a caller.
type dialogPageCursor struct {
	folder int
	id     int
	date   int
	peer   tg.InputPeerClass
}

type dialogMetadataPage struct {
	Dialogs     []dialogMetadata
	Next        *dialogPageCursor
	End         bool
	Partial     string
	Unsupported int
	users       []tg.UserClass
	chats       []tg.ChatClass
}

const dialogMetadataProof = "typed_dialogs_v1"

func fetchDialogMetadataPage(ctx context.Context, api *tg.Client, folder, limit int, cursor *dialogPageCursor) (dialogMetadataPage, error) {
	if (folder != 0 && folder != 1) || limit < 1 || limit > 100 {
		return dialogMetadataPage{}, fmt.Errorf("invalid dialog folder or page size")
	}
	req := &tg.MessagesGetDialogsRequest{Limit: limit, ExcludePinned: true, OffsetPeer: &tg.InputPeerEmpty{}}
	req.SetFolderID(folder)
	if cursor != nil {
		if cursor.folder != folder || cursor.peer == nil {
			return dialogMetadataPage{}, fmt.Errorf("invalid dialog cursor for folder")
		}
		req.OffsetID, req.OffsetDate, req.OffsetPeer = cursor.id, cursor.date, cursor.peer
	}
	reply, err := api.MessagesGetDialogs(ctx, req)
	if err != nil {
		return dialogMetadataPage{}, fmt.Errorf("get dialogs: %w", err)
	}

	var rows []tg.DialogClass
	var messages []tg.MessageClass
	var terminal bool
	var entities peer.Entities
	out := dialogMetadataPage{}
	switch result := reply.(type) {
	case *tg.MessagesDialogs:
		rows, messages, terminal = result.Dialogs, result.Messages, true
		out.users, out.chats = result.Users, result.Chats
		entities = peer.EntitiesFromResult(result)
	case *tg.MessagesDialogsSlice:
		out.users, out.chats = result.Users, result.Chats
		if len(result.Dialogs) == 0 {
			// A slice does not establish exhaustion. In particular its count can
			// refer to rows the current bounded walk never saw.
			out.Partial = "terminal_unconfirmed"
			return out, nil
		}
		rows, messages = result.Dialogs, result.Messages
		entities = peer.EntitiesFromResult(result)
	default:
		return dialogMetadataPage{Partial: "unexpected_reply"}, nil
	}

	var last *tg.Dialog
	archiveMarker := false
	for _, row := range rows {
		if marker, ok := row.(*tg.DialogFolder); ok {
			if folder == 0 && marker.Folder.ID == 1 && !archiveMarker {
				archiveMarker = true
				continue
			}
			out.Unsupported++
			continue
		}
		dialog, ok := row.(*tg.Dialog)
		if !ok || !dialogInFolder(dialog, folder) {
			out.Unsupported++
			continue
		}
		if dialog.Pinned {
			out.Partial = "unexpected_reply"
			return out, nil
		}
		last = dialog
		key, ok := metadataPeer(dialog.Peer)
		if !ok {
			out.Unsupported++
			continue
		}
		if cursor != nil && sameDialogOffset(entities.OffsetPeer(dialog.Peer), cursor.peer) {
			out.Partial = "cursor_not_advanced"
			continue
		}
		out.Dialogs = append(out.Dialogs, key)
	}
	if out.Unsupported != 0 {
		out.Partial = "unsupported_dialog"
	}
	if terminal {
		out.End = out.Partial == ""
		return out, nil
	}
	if out.Partial != "" {
		return out, nil
	}
	if last == nil {
		out.Partial = "cursor_unavailable"
		return out, nil
	}
	key, ok := metadataPeer(last.Peer)
	if !ok {
		out.Partial = "cursor_unavailable"
		return out, nil
	}
	for _, msg := range messages {
		top, ok := msg.(tg.NotEmptyMessage)
		if !ok || top.GetID() != last.TopMessage || top.GetDate() <= 0 {
			continue
		}
		messageKey, ok := metadataPeer(top.GetPeerID())
		if !ok || messageKey != key {
			continue
		}
		offset := entities.OffsetPeer(last.Peer)
		next := &dialogPageCursor{folder: folder, id: top.GetID(), date: top.GetDate(), peer: offset}
		if cursor != nil && next.id == cursor.id && next.date == cursor.date && sameDialogOffset(next.peer, cursor.peer) {
			out.Dialogs = nil
			out.Partial = "cursor_not_advanced"
			return out, nil
		}
		out.Next = next
		return out, nil
	}
	out.Partial = "cursor_unavailable"
	return out, nil
}

func dialogInFolder(dialog *tg.Dialog, folder int) bool {
	reported, present := dialog.GetFolderID()
	return !present || reported == folder
}

func sameDialogOffset(a, b tg.InputPeerClass) bool {
	var first, second dialogs.DialogKey
	return first.FromInputPeer(a) == nil && second.FromInputPeer(b) == nil && first == second
}

func metadataPeer(p tg.PeerClass) (dialogMetadata, bool) {
	switch p := p.(type) {
	case *tg.PeerUser:
		return dialogMetadata{"user", p.UserID}, p.UserID > 0
	case *tg.PeerChat:
		return dialogMetadata{"chat", p.ChatID}, p.ChatID > 0
	case *tg.PeerChannel:
		return dialogMetadata{"channel", p.ChannelID}, p.ChannelID > 0
	default:
		return dialogMetadata{}, false
	}
}

type dialogMetadataScan struct {
	Dialogs     []dialogMetadata `json:"dialogs"`
	Proof       string           `json:"proof"`
	Status      string           `json:"status"`
	Reason      string           `json:"reason,omitempty"`
	Unsupported int              `json:"unsupported"`
	Next        string           `json:"next,omitempty"`
}

type dialogCursorKey struct {
	id, date int
	peer     dialogs.DialogKey
}

// dialogResume carries only the ordering key. Telegram does not use the
// access hash to order dialogs; it is deliberately absent from this wire type.
type dialogResume struct {
	Account string         `json:"account"`
	Folder  int            `json:"folder"`
	ID      int            `json:"id"`
	Date    int            `json:"date"`
	Peer    dialogMetadata `json:"peer"`
}

func (r dialogResume) offset() (*dialogPageCursor, error) {
	if r.ID == 0 && r.Date == 0 && r.Peer == (dialogMetadata{}) {
		return nil, nil
	}
	var p tg.InputPeerClass
	switch r.Peer.Type {
	case "user":
		p = &tg.InputPeerUser{UserID: r.Peer.ID}
	case "chat":
		p = &tg.InputPeerChat{ChatID: r.Peer.ID}
	case "channel":
		p = &tg.InputPeerChannel{ChannelID: r.Peer.ID}
	}
	if p == nil || r.Peer.ID <= 0 || r.ID <= 0 || r.Date <= 0 || r.ID > 1<<31-1 || r.Date > 1<<31-1 {
		return nil, fmt.Errorf("invalid dialog resume offset")
	}
	return &dialogPageCursor{folder: r.Folder, id: r.ID, date: r.Date, peer: p}, nil
}

func parseDialogResume(value, account string, folder int) (*dialogResume, error) {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	var state dialogResume
	if len(value) > 1024 || err != nil || json.Unmarshal(raw, &state) != nil ||
		state.Account != account || state.Folder != folder {
		return nil, fmt.Errorf("invalid dialog resume state")
	}
	canonical, _ := json.Marshal(state)
	if base64.RawURLEncoding.EncodeToString(canonical) != value {
		return nil, fmt.Errorf("noncanonical dialog resume state")
	}
	if _, err := state.offset(); err != nil {
		return nil, err
	}
	return &state, nil
}

func encodeDialogResume(account string, folder int, cursor *dialogPageCursor) string {
	r := dialogResume{Account: account, Folder: folder}
	if cursor != nil {
		r.ID, r.Date = cursor.id, cursor.date
		switch p := cursor.peer.(type) {
		case *tg.InputPeerUser:
			r.Peer = dialogMetadata{"user", p.UserID}
		case *tg.InputPeerChat:
			r.Peer = dialogMetadata{"chat", p.ChatID}
		case *tg.InputPeerChannel:
			r.Peer = dialogMetadata{"channel", p.ChannelID}
		default:
			return ""
		}
	}
	data, _ := json.Marshal(r)
	return base64.RawURLEncoding.EncodeToString(data)
}

func scanDialogMetadata(ctx context.Context, api *tg.Client, m *peers.Manager, folder int, account string, resume *dialogResume) dialogMetadataScan {
	out := dialogMetadataScan{Dialogs: []dialogMetadata{}, Proof: dialogMetadataProof, Status: "partial"}
	var cursor *dialogPageCursor
	seen := map[dialogMetadata]bool{}
	visited := map[dialogCursorKey]bool{}
	add := func(row dialogMetadata) {
		seen[row] = true
		if len(out.Dialogs) < 1000 {
			out.Dialogs = append(out.Dialogs, row)
		} else if out.Reason == "" {
			out.Reason = "output_limit"
		}
	}
	if resume != nil {
		cursor, _ = resume.offset()
	}
	initial := cursor
	if resume == nil {
		pinned, err := api.MessagesGetPinnedDialogs(ctx, folder)
		if err != nil {
			out.Reason = dialogScanFailure(ctx, err)
			return out
		}
		if err := m.Apply(ctx, pinned.Users, pinned.Chats); err != nil {
			out.Reason = "source_error"
			return out
		}
		archiveMarker := false
		for _, row := range pinned.Dialogs {
			if marker, ok := row.(*tg.DialogFolder); ok {
				if folder == 0 && marker.Folder.ID == 1 && !archiveMarker {
					archiveMarker = true
					continue
				}
			}
			if dialog, ok := row.(*tg.Dialog); ok && dialogInFolder(dialog, folder) {
				if key, ok := metadataPeer(dialog.Peer); ok {
					if seen[key] {
						out.Reason = "dialog_overlap"
					} else {
						add(key)
					}
					continue
				}
			}
			out.Unsupported++
			out.Reason = "unsupported_dialog"
		}
	}
	pause := func(reason string) dialogMetadataScan {
		if out.Reason == "" {
			out.Reason = reason
			next := encodeDialogResume(account, folder, cursor)
			if resume != nil && next == encodeDialogResume(account, folder, initial) {
				out.Reason = "cursor_not_advanced"
			} else {
				out.Next = next
			}
		}
		return out
	}
	for ctx.Err() == nil {
		page, err := fetchDialogMetadataPage(ctx, api, folder, 100, cursor)
		if err != nil {
			reason := dialogScanFailure(ctx, err)
			if reason == "time_budget" {
				return pause(reason)
			}
			out.Reason = reason
			return out
		}
		// Persist each fetched page before exposing its rows or a resume cursor.
		if err := m.Apply(ctx, page.users, page.chats); err != nil {
			out.Reason = "source_error"
			return out
		}
		if len(out.Dialogs) > 900 && len(out.Dialogs)+len(page.Dialogs) > 1000 {
			return pause("output_limit")
		}
		if page.Next != nil {
			key := dialogCursorKey{id: page.Next.id, date: page.Next.date}
			if key.peer.FromInputPeer(page.Next.peer) != nil {
				out.Reason = "cursor_unavailable"
				return out
			}
			if visited[key] {
				out.Reason = "cursor_not_advanced"
				return out
			}
			visited[key] = true
		}
		for _, row := range page.Dialogs {
			if !seen[row] {
				add(row)
			} else if out.Reason == "" {
				out.Reason = "dialog_overlap"
			}
		}
		out.Unsupported += page.Unsupported
		if page.Partial != "" {
			out.Reason = page.Partial
		}
		if page.End {
			if out.Reason == "" {
				out.Status = "complete"
			}
			return out
		}
		if page.Next == nil {
			return out
		}
		cursor = page.Next
	}
	return pause("time_budget")
}

func dialogScanFailure(ctx context.Context, err error) string {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		return "time_budget"
	}
	return "source_error"
}

func (a *app) readDialogMetadata(ctx context.Context, api *tg.Client, folder int, account string, resume *dialogResume) dialogMetadataScan {
	m, err := a.manager(api)
	if err != nil {
		return dialogMetadataScan{Dialogs: []dialogMetadata{}, Proof: dialogMetadataProof, Status: "partial", Reason: "source_error"}
	}
	return scanDialogMetadata(ctx, api, m.Manager, folder, account, resume)
}

func (a *app) newChatsMetadataCmd() *cobra.Command {
	var folder, resume string
	cmd := &cobra.Command{
		Use:   "metadata",
		Short: "List bounded dialog metadata without message previews",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if a.accountFlag == "all" {
				return fmt.Errorf("dialog metadata requires one account")
			}
			if folder != "ordinary" && folder != "archive" {
				return fmt.Errorf("specify ordinary or archive")
			}
			folderID := 0
			if folder == "archive" {
				folderID = 1
			}
			labels, err := a.selectedLabels()
			if err != nil {
				return err
			}
			var state *dialogResume
			if resume != "" {
				state, err = parseDialogResume(resume, labels[0], folderID)
				if err != nil {
					return err
				}
			}
			return a.run(cmd.Context(), runParams{auth: authUser}, func(ctx context.Context, api *tg.Client) error {
				scanCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				return a.printer.Emit(a.readDialogMetadata(scanCtx, api, folderID, labels[0], state))
			})
		},
	}
	cmd.Flags().StringVar(&folder, "folder", "", "ordinary or archive")
	cmd.Flags().StringVar(&resume, "resume", "", "server-side ordering state from the preceding metadata scan")
	return cmd
}
