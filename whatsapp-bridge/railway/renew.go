package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

var noRefresh = errors.New("media renewal unavailable")

// Only request re-upload from the owner's paired phone, for the exact
// stored message. Never use a sender-provided URL or retry a denial.
func (a *app) renewPath(ctx context.Context, i *types.MessageInfo, key []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	replies := make(chan *events.MediaRetry, 1)
	id := a.client.AddEventHandler(func(e any) {
		r, ok := e.(*events.MediaRetry)
		if !ok || r.MessageID != i.ID || r.ChatID.ToNonAD() != i.Chat || r.FromMe != i.IsFromMe {
			return
		}
		select {
		case replies <- r:
		default:
		}
	})
	defer a.client.RemoveEventHandler(id)
	if err := a.client.SendMediaRetryReceipt(ctx, i, key); err != nil {
		return "", noRefresh
	}
	select {
	case <-ctx.Done():
		return "", noRefresh
	case reply := <-replies:
		n, err := whatsmeow.DecryptMediaRetryNotification(reply, key)
		if err != nil {
			return "", err
		}
		if n.GetResult() == waMmsRetry.MediaRetryNotification_NOT_FOUND {
			return "", whatsmeow.ErrMediaNotAvailableOnPhone
		}
		if n.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS {
			return "", noRefresh
		}
		return n.GetDirectPath(), nil
	}
}

func (a *app) downloadSource(ctx context.Context, q MediaRequest, r reference, f *os.File) error {
	err := a.fetch(ctx, r, limitedFile{f})
	if a.renew == nil || len(r.Key) != 32 || !(errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)) {
		return err
	}
	var i types.MessageInfo
	var sender string
	if a.db.QueryRowContext(ctx, "SELECT sender,is_from_me FROM messages WHERE chat_jid=? AND id=?", q.Chat, q.ID).Scan(&sender, &i.IsFromMe) != nil {
		return noRefresh
	}
	i.ID = q.ID
	i.Chat, err = types.ParseJID(q.Chat)
	if err != nil {
		return noRefresh
	}
	i.IsGroup = i.Chat.Server == types.GroupServer
	if i.IsGroup {
		i.Sender, err = types.ParseJID(sender)
		if err != nil || i.Sender.IsEmpty() {
			return noRefresh
		}
	}
	path, err := a.renew(ctx, &i, r.Key)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(path, "/") {
		return noRefresh
	}
	r.Path = path
	if err = f.Truncate(0); err != nil {
		return err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return a.fetch(ctx, r, limitedFile{f})
}
