package openaivideo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
)

const (
	maxViewPages   = 8
	maxCursorBytes = 8192
	maxAudioClips  = 16
)

type audioKey struct{}

// WithAudio enables audio for this inspection after the gateway has checked
// both the account's mapped model and the operator's video policy.
func WithAudio(ctx context.Context) context.Context {
	return context.WithValue(ctx, audioKey{}, true)
}

func audioEnabled(ctx context.Context) bool {
	enabled, _ := ctx.Value(audioKey{}).(bool)
	return enabled
}

// Window contains the ordered frames and audio clips for one video_read call.
// The upstream may return the audio on a page containing no images at all.
type Window struct {
	Frames []string
	Audio  []string
	// The actual window can end earlier than requested at end of file.
	End           float64
	Duration      float64
	NoAudioStream bool
}

func (w Window) size() int {
	n := 0
	for _, frame := range w.Frames {
		n += len(frame)
	}
	for _, clip := range w.Audio {
		n += len(clip)
	}
	return n
}

func (w Window) description(start, end, fps float64, withAudio bool, remaining int) string {
	if len(w.Frames) == 0 && len(w.Audio) == 0 {
		return fmt.Sprintf("0 frames returned for [%g, %g) seconds at %g fps (end of video reached). %d further reads available.", start, end, fps, remaining)
	}
	message := fmt.Sprintf("%d frames follow in order for [%g, %g) seconds at %g fps.", len(w.Frames), start, end, fps)
	switch {
	case len(w.Audio) > 0:
		message += fmt.Sprintf(" Then %d audio clip(s) in chronological order for the same interval.", len(w.Audio))
	case withAudio && w.NoAudioStream:
		message += " This video has no audio track."
	case withAudio:
		message += " No audio was returned for this interval. Do not infer sounds."
	}
	if w.Duration > 0 {
		message += fmt.Sprintf(" Video duration: %g seconds.", w.Duration)
	}
	return fmt.Sprintf("%s %d further reads available.", message, remaining)
}

// View uses a single MCP session for all pages. Keep the original window and
// modalities unchanged when following a cursor, even after the last frame.
func (r Remote) View(ctx context.Context, ref string, start, end, fps float64) (Window, error) {
	if err := r.checkReady(); err != nil {
		return Window{}, err
	}
	if len(ref) > maxSourceRef || !strings.HasPrefix(ref, fileURIPrefix) || !validFileID(strings.TrimPrefix(ref, fileURIPrefix)) {
		return Window{}, errors.New("openaivideo: source ref must be sediment://file_<id>")
	}
	if start < 0 || math.IsNaN(start) || math.IsInf(start, 0) || math.IsNaN(end) || math.IsInf(end, 0) {
		return Window{}, errors.New("openaivideo: start and end must be finite and start must be >= 0")
	}
	if end > 0 && end <= start {
		return Window{}, errors.New("openaivideo: end must be greater than start")
	}
	if fps > 60 || math.IsNaN(fps) {
		return Window{}, errors.New("openaivideo: fps must be in (0,60] or nonpositive for the default")
	}

	withAudio := audioEnabled(ctx)
	modalities := []string{"frames"}
	if withAudio {
		modalities = append(modalities, "audio")
	}
	args := ojson.NewDocString(`{}`)
	if err := setAll(args, "source_ref", ref, "start", start, "resolution", viewResolution, "modalities", modalities); err != nil {
		return Window{}, err
	}
	if end > 0 {
		if err := args.Set("end", end); err != nil {
			return Window{}, err
		}
	}
	if fps > 0 {
		if err := args.Set("fps", fps); err != nil {
			return Window{}, err
		}
	}

	budget := mediaByteBudgetFromContext(ctx)
	if budget <= 0 {
		return Window{}, NewMediaBudgetExceededError()
	}
	session := &mcpSession{
		remote:         r,
		workingLease:   WorkingLeaseFromContext(ctx),
		headerTimeout:  r.effectiveHeaderTimeout(),
		idleReadTimout: r.effectiveIdleReadTimeout(),
	}
	defer session.close(ctx)
	if err := session.initialize(ctx); err != nil {
		return Window{}, err
	}

	var window Window
	seen := make(map[string]bool)
	// Refund every page of a failed window, never media from earlier rounds.
	committed := false
	defer func() {
		if !committed {
			session.workingLease.ReleaseMediaBytes(int64(window.size()))
		}
	}()
	for page := 1; page <= maxViewPages; page++ {
		if err := ctx.Err(); err != nil {
			return Window{}, err
		}
		remaining := budget - window.size()
		if remaining <= 0 {
			return Window{}, NewMediaBudgetExceededError()
		}
		cursor, err := session.readViewPage(ctx, page, args, &window, withAudio, remaining)
		if err != nil {
			return Window{}, err
		}
		if cursor == "" {
			if len(window.Frames) == 0 && len(window.Audio) == 0 {
				return Window{}, ErrNoVideoFrames
			}
			committed = true
			return window, nil
		}
		if seen[cursor] {
			return Window{}, errors.New("openaivideo: repeated video_view cursor")
		}
		seen[cursor] = true
		if err := args.Set("cursor", cursor); err != nil {
			return Window{}, err
		}
	}
	return Window{}, errors.New("openaivideo: video_view exceeded page limit")
}

func (s *mcpSession) readViewPage(ctx context.Context, id int, args *ojson.Doc, window *Window, withAudio bool, remaining int) (string, error) {
	call := ojson.NewDocString(`{"jsonrpc":"2.0","method":"tools/call","params":{}}`)
	if err := setAll(call,
		"id", id,
		"params.name", videoViewTool,
		"params._meta._codex_apps.resource_uri", videoViewResourceURI,
		"params._meta._codex_apps.contains_mcp_source", true,
		"params._meta._codex_apps.call_id", "call_"+uuid.NewString(),
	); err != nil {
		return "", err
	}
	if err := call.SetRawBytes("params.arguments", args.Bytes()); err != nil {
		return "", err
	}
	s.toolReadLimit = int64(remaining) + mcpEnvelopeOverheadBytes
	defer s.workingLease.ClearReadBytes()
	result, err := s.request(ctx, call.Bytes(), strconv.Itoa(id))
	if err != nil {
		return "", err
	}
	return window.appendPage(result, withAudio, remaining, s.workingLease)
}

func (w *Window) appendPage(result []byte, withAudio bool, remaining int, lease *WorkingLease) (string, error) {
	result = bytes.TrimSpace(result)
	if len(result) == 0 || result[0] != '{' || !ojson.ValidBytes(result) {
		return "", errors.New("openaivideo: invalid video_view result")
	}
	// NewDoc reads directly from the leased buffer. ParseBytes would copy
	// the whole page, including multi-megabyte base64 clips.
	parsed := ojson.NewDoc(result)
	content := parsed.Get("content")
	if !content.IsArray() {
		return "", errors.New("openaivideo: missing video_view content array")
	}
	if flag := parsed.Get("isError"); flag.Exists() && flag.Type != ojson.Null && !flag.IsBool() {
		return "", errors.New("openaivideo: invalid video_view isError")
	}
	if parsed.Get("isError").Bool() {
		return "", errors.New("openaivideo: video_view failed")
	}
	var header string
	for _, block := range content.Array() {
		if !block.IsObject() {
			return "", errors.New("openaivideo: invalid video_view content block")
		}
		var dst *[]string
		mime := block.Get("mimeType").String()
		switch block.Get("type").String() {
		case "text":
			if header == "" {
				header = block.Get("text").String()
			}
			continue
		case "image":
			if len(w.Frames) >= maxFrames {
				continue
			}
			if !validImageMIME(mime) {
				return "", errors.New("openaivideo: unsupported video frame type")
			}
			dst = &w.Frames
		case "audio":
			if !withAudio {
				continue
			}
			if len(w.Audio) >= maxAudioClips {
				return "", errors.New("openaivideo: too many audio clips")
			}
			mime = videoAudioMIME(mime)
			if mime == "" {
				return "", errors.New("openaivideo: unsupported video audio type")
			}
			dst = &w.Audio
		default:
			continue
		}
		data := block.Get("data")
		size := len("data:;base64,") + len(mime) + len(data.String())
		if size > remaining {
			return "", NewMediaBudgetExceededError()
		}
		if data.Type != ojson.String || !validStdBase64(data.String()) {
			return "", errors.New("openaivideo: invalid base64 media")
		}
		if err := lease.AddMediaBytes(int64(size)); err != nil {
			return "", err
		}
		*dst = append(*dst, "data:"+mime+";base64,"+data.String())
		remaining -= size
	}
	// Never send MCP text, cursor contents or arbitrary metadata to inference.
	meta := ojson.Parse(header)
	if !meta.IsObject() {
		meta = parsed.Get("structuredContent")
	}
	if end := meta.Get("window_seconds.1"); end.Type == ojson.Number && end.Float() > 0 {
		w.End = end.Float()
	}
	if duration := meta.Get("duration_seconds"); duration.Type == ojson.Number && duration.Float() > 0 && !math.IsInf(duration.Float(), 0) {
		w.Duration = duration.Float()
	}
	status := meta.Get("audio_status").String()
	if status == "no_audio_stream" || meta.Get("has_audio").Type == ojson.False {
		w.NoAudioStream = true
	}
	next := meta.Get("next_cursor")
	if next.Exists() && next.Type != ojson.Null && next.Type != ojson.String {
		return "", errors.New("openaivideo: invalid video_view cursor")
	}
	cursor := next.String()
	if !next.Exists() {
		// Older tool versions use a space-separated next_cursor=... field.
		for _, field := range strings.Fields(header) {
			if value, ok := strings.CutPrefix(field, "next_cursor="); ok {
				cursor = value
				break
			}
		}
	}
	if len(cursor) > maxCursorBytes || strings.ContainsAny(cursor, "\r\n\x00") {
		return "", errors.New("openaivideo: invalid video_view cursor")
	}
	if withAudio && cursor == "" && status == "pending" {
		return "", errors.New("openaivideo: missing continuation for pending audio")
	}
	// The next page must not keep the previous MCP read buffer alive.
	return strings.Clone(cursor), nil
}

func videoAudioMIME(mime string) string {
	switch strings.ToLower(mime) {
	case "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave":
		return "audio/wav"
	case "audio/mp3", "audio/mpeg":
		return "audio/mpeg"
	case "audio/ogg", "audio/aac", "audio/mp4", "audio/webm", "audio/flac":
		return strings.ToLower(mime)
	default:
		return ""
	}
}
