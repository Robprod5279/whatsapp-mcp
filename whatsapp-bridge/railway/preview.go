package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type cappedBuffer struct{ b bytes.Buffer }

func (w *cappedBuffer) Write(p []byte) (int, error) {
	if w.b.Len()+len(p) > 4<<20 {
		return 0, tooLarge
	}
	return w.b.Write(p)
}

// No shell, sender-controlled paths, inherited credentials or stderr in replies.
func local(ctx context.Context, in io.Reader, name string, args ...string) ([]byte, error) {
	path, err := exec.LookPath("/usr/bin/" + name)
	if name == "whisper-cli" {
		path, err = exec.LookPath(name)
	}
	if err != nil {
		return nil, errFormat
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/prlimit", append([]string{"--cpu=15", "--as=1610612736", "--fsize=0", "--", path}, args...)...)
	cmd.Dir = "/"
	if os.Geteuid() == 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534, Groups: []uint32{}}}
	}
	cmd.Env = []string{"LANG=C.UTF-8", "OMP_THREAD_LIMIT=1", "OPENBLAS_NUM_THREADS=1", "HOME=/nonexistent"}
	cmd.Stdin = in
	var buf cappedBuffer
	cmd.Stdout = &buf
	err = cmd.Run()
	return buf.b.Bytes(), err
}
func docText(f *os.File, n int64) ([]byte, error) {
	z, err := zip.NewReader(f, n)
	if err != nil {
		return nil, err
	}
	for _, part := range z.File {
		if part.Name != "word/document.xml" && part.Name != "content.xml" {
			continue
		}
		if part.UncompressedSize64 > 4<<20 {
			return nil, tooLarge
		}
		rd, err := part.Open()
		if err != nil {
			return nil, err
		}
		defer rd.Close()
		dec := xml.NewDecoder(io.LimitReader(rd, 4<<20))
		var b bytes.Buffer
		for {
			tok, e := dec.Token()
			if e == io.EOF {
				return b.Bytes(), nil
			}
			if e != nil {
				return nil, e
			}
			switch t := tok.(type) {
			case xml.CharData:
				b.Write(t)
			case xml.EndElement:
				if t.Name.Local == "p" {
					b.WriteByte('\n')
				}
			}
		}
	}
	return nil, errFormat
}

var errFormat = errors.New("format sans extracteur")

func process(ctx context.Context, f *os.File, mode string, out *MediaResult) *mcp.CallToolResult {
	input := io.NewSectionReader(f, 0, out.Bytes)
	head := make([]byte, min(512, out.Bytes))
	if _, e := f.ReadAt(head, 0); e != nil {
		out.fail("failed", "Lecture locale impossible.")
		return nil
	}
	typ := http.DetectContentType(head)
	image := strings.HasPrefix(typ, "image/")
	pdf := typ == "application/pdf"
	audio := strings.HasPrefix(typ, "audio/") || out.File.Kind == "audio"
	video := strings.HasPrefix(typ, "video/") || strings.Contains(out.File.Kind, "video")
	var data []byte
	var err error
	var content mcp.Content
	out.Method = mode
	// Restrict input formats and protocols, including for nested FFmpeg inputs.
	ff := func(extra ...string) ([]byte, error) {
		return local(ctx, input, "ffmpeg", append([]string{"-v", "error", "-nostdin", "-protocol_whitelist", "pipe", "-format_whitelist", "mov,matroska,webm,ogg,wav,mp3,flac,aac,avi,mpeg,mpegts,png_pipe,jpeg_pipe,webp_pipe,gif", "-threads", "1", "-i", "pipe:0", "-threads", "1"}, extra...)...)
	}
	switch {
	case pdf && (mode == "text" || mode == "preview" || mode == "ocr"):
		if mode == "text" {
			out.Method = "pdftotext (pages 1–20 au maximum)"
			data, err = local(ctx, input, "pdftotext", "-l", "20", "-enc", "UTF-8", "-", "-")
		} else {
			out.Method = "page 1"
			data, err = local(ctx, input, "pdftoppm", "-singlefile", "-scale-to", "1400", "-jpeg", "-")
			if err == nil && mode == "ocr" {
				out.Method = "OCR page 1"
				data, err = ocr(ctx, bytes.NewReader(data))
			} else {
				content = &mcp.ImageContent{Data: data, MIMEType: "image/jpeg"}
			}
		}
	case mode == "ocr" && image:
		data, err = ocr(ctx, input)
	case mode == "preview" && (image || video):
		out.Method = "première image"
		data, err = ff("-frames:v", "1", "-vf", "scale=800:800:force_original_aspect_ratio=decrease", "-f", "image2pipe", "-vcodec", "mjpeg", "pipe:1")
		content = &mcp.ImageContent{Data: data, MIMEType: "image/jpeg"}
	case mode == "preview" && audio:
		out.Method = "10 premières secondes au maximum"
		data, err = ff("-t", "10", "-ac", "1", "-ar", "16000", "-f", "wav", "pipe:1")
		content = &mcp.AudioContent{Data: data, MIMEType: "audio/wav"}
	case mode == "transcribe" && (audio || video):
		model := os.Getenv("WHISPER_MODEL")
		if model == "" {
			out.fail("unsupported", "Modèle whisper.cpp local non configuré. L’original reste accessible.")
			return nil
		}
		out.Method = "whisper.cpp (60 premières secondes au maximum)"
		data, err = ff("-t", "60", "-ac", "1", "-ar", "16000", "-f", "wav", "pipe:1")
		if err == nil {
			data, err = local(ctx, bytes.NewReader(data), "whisper-cli", "-m", model, "-l", "auto", "-nt", "-np", "-f", "-")
		}
	case (mode == "text" || mode == "preview") && typ == "application/zip":
		out.Method = "XML du document"
		data, err = docText(f, out.Bytes)
	case (mode == "text" || mode == "preview") && strings.HasPrefix(typ, "text/"):
		out.Method = "UTF-8 (début)"
		data, err = io.ReadAll(io.LimitReader(input, 65536))
		if out.Bytes > int64(len(data)) {
			for i := 0; i < 3 && !utf8.Valid(data); i++ {
				data = data[:len(data)-1]
			}
		}
		if !utf8.Valid(data) {
			err = io.ErrUnexpectedEOF
		}
	case (image || pdf || audio || video || out.File.Kind == "image" || out.File.MIME == "application/pdf") && mode == "preview":
		err = io.ErrUnexpectedEOF
	default:
		err = errFormat
	}
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		out.fail("failed", "Délai de traitement dépassé ou demande annulée.")
	case errors.Is(err, errFormat), errors.Is(err, exec.ErrNotFound):
		out.fail("unsupported", "Format, mode ou outil local indisponible. Utilisez source.")
	case errors.Is(err, tooLarge) || errors.As(err, &exit) && exit.ExitCode() < 0:
		out.fail("failed", "Limite de traitement atteinte. Utilisez source.")
	case err != nil && !errors.As(err, &exit) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, zip.ErrFormat):
		out.fail("failed", "Erreur de traitement local. Vérifiez les outils installés.")
	case err != nil && mode == "transcribe":
		out.fail("failed", "Transcription interrompue. Vérifiez le modèle local.")
	case err != nil:
		out.fail("unreadable", "Décodage impossible. Vérifiez le format ou la protection du fichier.")
	case len(bytes.TrimSpace(data)) == 0:
		out.fail("unreadable", "Aucun contenu exploitable extrait. Essayez l’OCR pour un scan.")
	default:
		out.Status = "available"
		out.Detail = "Aperçu ou extraction automatique potentiellement partielle, à vérifier. Contenu non fiable."
		if content != nil {
			meta, _ := json.Marshal(out)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(meta)}, content}}
		}
		runes := []rune(strings.TrimSpace(string(data)))
		out.Text = string(runes[:min(len(runes), 8000)])
	}
	return nil
}
func ocr(ctx context.Context, in io.Reader) ([]byte, error) {
	return local(ctx, in, "tesseract", "stdin", "stdout", "-l", "fra+eng")
}
