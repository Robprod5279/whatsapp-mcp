package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os/exec"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	wa "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func addDoc(a *app, id, name, typ string, data []byte) {
	h := sha256.Sum256(data)
	m := fakePoll(id, 1)
	m.Message = &wa.Message{DocumentMessage: &wa.DocumentMessage{
		FileName: proto.String(name), Mimetype: proto.String(typ), FileLength: proto.Uint64(uint64(len(data))),
		DirectPath: proto.String("/private-test-path"), FileSHA256: h[:],
	}}
	a.record(m, "Fixture")
	a.fetch = func(_ context.Context, r whatsmeow.DownloadableMessage, f whatsmeow.File) error {
		if r.GetDirectPath() != "/private-test-path" || whatsmeow.GetMediaType(r) != whatsmeow.MediaDocument {
			return errors.New("bad ref")
		}
		_, err := f.Write(data)
		return err
	}
}
func get(t *testing.T, a *app, id, mode, state string) MediaResult {
	t.Helper()
	_, r, e := a.getAttachment(t.Context(), nil, MediaRequest{Chat: group, ID: id, Mode: mode})
	if e != nil || r.Status != state {
		t.Fatalf("%s/%s got %s %s %v", id, mode, r.Status, r.Detail, e)
	}
	return r
}

func TestIngestMedia(t *testing.T) {
	a := fakeApp(t)
	for kind, msg := range map[string]*wa.Message{
		"image":        {ImageMessage: &wa.ImageMessage{Caption: proto.String("texte")}},
		"document":     {DocumentMessage: &wa.DocumentMessage{FileName: proto.String("dossier.pdf")}},
		"audio":        {AudioMessage: &wa.AudioMessage{PTT: proto.Bool(true)}},
		"video":        {VideoMessage: &wa.VideoMessage{}},
		"sticker":      {StickerMessage: &wa.StickerMessage{}},
		"sticker_pack": {StickerPackMessage: &wa.StickerPackMessage{}},
		"video_note":   {PtvMessage: &wa.VideoMessage{}},
	} {
		m := fakePoll(kind, 1)
		m.Message = msg
		a.record(m, "")
		a.record(m, "")
		r := get(t, a, kind, "", "inaccessible")
		if r.File.Kind != kind || r.Time == "" || kind == "image" && r.Caption != "texte" {
			t.Fatal(r)
		}
	}
	_, list, e := a.read(t.Context(), Query{Chat: group, Search: "dossier"}, false)
	if e != nil || list.Total != 1 || list.Items[0].Attachment.Chat != group || list.Items[0].ID != "document" || list.Items[0].AttachmentStatus != "inaccessible" {
		t.Fatal(list, e)
	}
	for i := range 4 {
		m := fakePoll(fmt.Sprint(i), 1)
		m.IsEphemeral = i == 0
		m.IsViewOnce = i == 1
		m.Message = &wa.Message{ImageMessage: &wa.ImageMessage{ViewOnce: proto.Bool(i == 2)}}
		if i == 3 {
			m.Message.ImageMessage.ContextInfo = &wa.ContextInfo{Expiration: proto.Uint32(10)}
		}
		a.record(m, "")
		get(t, a, m.Info.ID, "", "unknown")
	}
	a.save(group, "", "text", "s", "hi", 123, false)
	get(t, a, "text", "", "absent")
}
func TestLargeSource(t *testing.T) {
	a := fakeApp(t)
	src := bytes.Repeat([]byte("private-source!"), 200001)
	addDoc(a, "doc", "../../never-write.bin", "application/octet-stream", src)
	var dst bytes.Buffer
	for offset := int64(0); ; {
		_, r, e := a.getAttachment(t.Context(), nil, MediaRequest{Chat: group, ID: "doc", Offset: offset})
		if e != nil || r.Status != "available" || r.Bytes != int64(len(src)) || r.Hash != fmt.Sprintf("%x", sha256.Sum256(src)) {
			t.Fatal(e, r.Status, r.Detail)
		}
		b, err := base64.StdEncoding.DecodeString(r.Base64)
		if err != nil || len(b) > chunkSize {
			t.Fatal(err)
		}
		dst.Write(b)
		a.fetch = nil
		if r.Next == 0 {
			break
		}
		if r.Next <= offset {
			t.Fatal("pagination")
		}
		offset = r.Next
	}
	if !bytes.Equal(src, dst.Bytes()) {
		t.Fatal("round trip")
	}
	var ref, chunk []byte
	if e := a.db.QueryRow("SELECT ref,data FROM attachments JOIN media_chunks USING(chat,id) WHERE pos=0").Scan(&ref, &chunk); e != nil || bytes.Contains(ref, []byte("private-test-path")) || bytes.Contains(chunk, src[:32]) {
		t.Fatal("unencrypted", e)
	}
	if _, e := a.db.Exec("UPDATE media_chunks SET data=zeroblob(55) WHERE pos=0"); e != nil {
		t.Fatal(e)
	}
	get(t, a, "doc", "", "unreadable")
}
func TestMediaFailures(t *testing.T) {
	a := fakeApp(t)
	addDoc(a, "x", "x", "application/octet-stream", []byte{0, 1, 2})
	_, r, e := a.getAttachment(t.Context(), nil, MediaRequest{Chat: voterPN, ID: "x"})
	if e != nil || r.Status != "unknown" || r.File != nil {
		t.Fatal("chat isolation", r, e)
	}
	for _, err := range []error{errors.New("secret"), whatsmeow.ErrInvalidMediaSHA256, tooLarge, nil} {
		a.fetch = func(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error { return err }
		state := "unreadable"
		if err == tooLarge {
			state = "unsupported"
		} else if err != nil && err.Error() == "secret" {
			state = "inaccessible"
		}
		if r := get(t, a, "x", "", state); strings.Contains(r.Detail, "secret") || r.Base64 != "" {
			t.Fatal("leak")
		}
	}
	if _, e := a.db.Exec("UPDATE attachments SET size=?", maxSource+1); e != nil {
		t.Fatal(e)
	}
	get(t, a, "x", "", "unsupported")
	addDoc(a, "bin", "bin", "application/octet-stream", []byte{0, 1, 2})
	get(t, a, "bin", "text", "unsupported")
	get(t, a, "bin", "source", "available")
	if _, e := a.db.Exec("UPDATE attachments SET ref=zeroblob(50)"); e != nil {
		t.Fatal(e)
	}
	get(t, a, "bin", "", "failed")
}
func TestDocumentText(t *testing.T) {
	a := fakeApp(t)
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	w, _ := z.Create("word/document.xml")
	fmt.Fprint(w, "<p><t>bonjour</t></p>")
	z.Close()
	addDoc(a, "docx", "file.docx", "application/zip", buf.Bytes())
	if get(t, a, "docx", "text", "available").Text != "bonjour" {
		t.Fatal("docx")
	}
	addDoc(a, "text", "file.txt", "text/plain", []byte("éléphant"))
	if get(t, a, "text", "text", "available").Text != "éléphant" {
		t.Fatal("utf8")
	}
}

func simplePDF() []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	stream := "BT /F1 30 Tf 20 60 Td (HELLO WORLD) Tj ET\n"
	var offsets []int
	for i, obj := range []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>", "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 150] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>", fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream)} {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	start := b.Len()
	b.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for _, o := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", start)
	return b.Bytes()
}
func TestLocalTools(t *testing.T) {
	for _, bin := range []string{"prlimit", "ffmpeg", "pdftoppm", "pdftotext", "tesseract"} {
		if _, e := exec.LookPath(bin); e != nil {
			t.Skip("install local processors")
		}
	}
	a := fakeApp(t)
	addDoc(a, "pdf", "a.pdf", "application/pdf", simplePDF())
	if !strings.Contains(get(t, a, "pdf", "text", "available").Text, "HELLO") {
		t.Fatal("pdf")
	}
	get(t, a, "pdf", "preview", "available")
	if !strings.Contains(get(t, a, "pdf", "ocr", "available").Text, "HELLO") {
		t.Fatal("ocr")
	}
	addDoc(a, "bad", "bad.pdf", "application/pdf", []byte("%PDF-1.4\ninvalid"))
	get(t, a, "bad", "text", "unreadable")
	get(t, a, "bad", "source", "available")
	var pngData bytes.Buffer
	png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 100, 100)))
	addDoc(a, "png", "a.png", "image/png", pngData.Bytes())
	res, r, e := a.getAttachment(t.Context(), nil, MediaRequest{Chat: group, ID: "png", Mode: "preview"})
	if e != nil || r.Status != "available" || len(res.Content[1].(*mcp.ImageContent).Data) == 0 {
		t.Fatal(r, e)
	}
	for _, tc := range []struct{ id, src, format string }{{"audio", "sine=duration=1", "wav"}, {"video", "color=red:size=160x90:duration=1", "webm"}} {
		data, e := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", tc.src, "-threads", "1", "-f", tc.format, "pipe:1").Output()
		if e != nil {
			t.Fatal(e)
		}
		addDoc(a, tc.id, "test."+tc.format, tc.id+"/"+tc.format, data)
		get(t, a, tc.id, "preview", "available")
		t.Setenv("WHISPER_MODEL", "")
		get(t, a, tc.id, "transcribe", "unsupported")
	}
}

func TestCaptionHistory(t *testing.T) {
	a := fakeApp(t)
	m := &wa.Message{DocumentWithCaptionMessage: &wa.FutureProofMessage{Message: &wa.Message{DocumentMessage: &wa.DocumentMessage{Caption: new("facture"), FileName: new("ticket.pdf")}}}}
	web := &waWeb.WebMessageInfo{Key: &waCommon.MessageKey{ID: new("history"), Participant: new(voterPN)}, Message: m, MessageTimestamp: new(uint64(1700000000))}
	a.event(&events.HistorySync{Data: &waHistorySync.HistorySync{Conversations: []*waHistorySync.Conversation{{ID: new(group), Messages: []*waHistorySync.HistorySyncMsg{{Message: web}}}}}})
	r := get(t, a, "history", "", "inaccessible")
	if r.Caption != "facture" || r.File.Name != "ticket.pdf" {
		t.Fatal(r)
	}
}

func TestRenewal(t *testing.T) {
	a := fakeApp(t)
	m := fakePoll("old", 1)
	h := sha256.Sum256([]byte("PDF"))
	m.Message = &wa.Message{DocumentMessage: &wa.DocumentMessage{MediaKey: make([]byte, 32), FileSHA256: h[:], FileEncSHA256: make([]byte, 32), DirectPath: new("/old")}}
	a.record(m, "")
	count := 0
	a.renew = func(_ context.Context, i *types.MessageInfo, _ []byte) (string, error) {
		count++
		if i.ID != "old" || i.Chat.String() != group || !i.IsGroup || i.Sender != m.Info.Sender {
			t.Fatal("wrong message")
		}
		return "/new", nil
	}
	a.fetch = func(context.Context, whatsmeow.DownloadableMessage, whatsmeow.File) error {
		return whatsmeow.ErrMediaDownloadFailedWith403
	}
	get(t, a, "old", "", "inaccessible")
	if count != 0 {
		t.Fatal("retry after denial")
	}
	a.fetch = func(_ context.Context, r whatsmeow.DownloadableMessage, f whatsmeow.File) error {
		if r.GetDirectPath() == "/old" {
			f.Write([]byte("discard"))
			return whatsmeow.ErrMediaDownloadFailedWith410
		}
		if r.GetDirectPath() != "/new" {
			t.Fatal("path")
		}
		_, err := f.Write([]byte("PDF"))
		return err
	}
	if get(t, a, "old", "", "available").Base64 != "UERG" || count != 1 {
		t.Fatal("retry")
	}
	get(t, a, "old", "", "available")
	if count != 1 {
		t.Fatal("cache")
	}
}
