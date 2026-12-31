package openaivideo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/stretchr/testify/require"
)

const (
	testFrame    = `{"type":"image","mimeType":"image/png","data":"AQID"}`
	testAudio    = `{"type":"audio","mimeType":"audio/wav","data":"UklGRg=="}`
	testFrameURL = "data:image/png;base64,AQID"
	testAudioURL = "data:audio/wav;base64,UklGRg=="
)

// Each response belongs to the same window and session. Exercise SSE as well
// as JSON on pages other than the initial tools/call.
func windowTransport(t *testing.T, pages ...string) *fakeTransport {
	t.Helper()
	n := 0
	return &fakeTransport{handle: mcpHandler(t, func() *http.Response {
		n++
		require.LessOrEqual(t, n, len(pages))
		raw := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, n, pages[n-1])
		if n%2 == 0 {
			return response(200, "text/event-stream", "event: message\ndata: "+raw+"\n\n")
		}
		return response(200, "application/json", raw)
	})}
}

func mediaPage(header string, blocks ...string) string {
	text, _ := json.Marshal(header)
	return `{"content":[` + strings.Join(append([]string{`{"type":"text","text":` + string(text) + `}`}, blocks...), ",") + "]}"
}

func TestViewCollectsAudioAfterFrames(t *testing.T) {
	first := mediaPage(`{"window_seconds":[2.0,4.75],"duration_seconds":4.75,"has_audio":true,"audio_status":"pending","next_cursor":"opaque+/="}`, testFrame)
	last := mediaPage(`{"audio_status":"present","next_cursor":null}`, testAudio)
	tr := windowTransport(t, first, last)
	store := NewStore()
	lease := store.NewWorkingLease()
	defer lease.ReleaseAll()
	ctx := WithWorkingLease(WithAudio(t.Context()), lease)
	window, err := newRemote(tr).View(ctx, "sediment://file_abc", 2, 6, 2)
	require.NoError(t, err)
	require.Equal(t, []string{testFrameURL}, window.Frames)
	require.Equal(t, []string{testAudioURL}, window.Audio)
	require.Equal(t, 4.75, window.End)
	require.Equal(t, 4.75, window.Duration)
	require.EqualValues(t, len(testFrameURL)+len(testAudioURL), store.WorkingUsed())
	reqs := tr.all()
	require.Len(t, reqs, 5)
	for i, req := range reqs[2:4] {
		require.Equal(t, "sess-1", req.Header.Get("Mcp-Session-Id"))
		require.EqualValues(t, i+1, ojson.Get(req.Body, "id").Int())
		args := ojson.Get(req.Body, "params.arguments")
		require.Equal(t, `["frames","audio"]`, args.Get("modalities").Raw)
		require.Equal(t, "sediment://file_abc", args.Get("source_ref").String())
		require.EqualValues(t, 2, args.Get("start").Float())
		require.EqualValues(t, 6, args.Get("end").Float())
		require.EqualValues(t, 2, args.Get("fps").Float())
		require.EqualValues(t, viewResolution, args.Get("resolution").Int())
		if i == 0 {
			require.False(t, args.Get("cursor").Exists())
		} else {
			require.Equal(t, "opaque+/=", args.Get("cursor").String())
		}
	}
	require.Equal(t, http.MethodDelete, reqs[4].Method)
	lease.ReleaseAll()
	require.Zero(t, store.WorkingUsed())
}

func TestViewAudioAtFrameLimit(t *testing.T) {
	// Longer clips may exhaust the entire frame allowance on the first
	// page and deliver the rest of the soundtrack on subsequent pages.
	other := strings.Replace(testAudio, "UklGRg==", "YWJj", 1)
	tr := windowTransport(t,
		mediaPage(`{"window_seconds":[0,58],"next_cursor":"p2"}`, imageBlocks(maxFrames), testAudio),
		mediaPage(`{"next_cursor":null}`, other))
	w, err := newRemote(tr).View(WithAudio(t.Context()), "sediment://file_abc", 0, 60, 0.2)
	require.NoError(t, err)
	require.Len(t, w.Frames, maxFrames)
	require.Equal(t, []string{testAudioURL, "data:audio/wav;base64,YWJj"}, w.Audio)
	require.Equal(t, 58.0, w.End)
}

func TestViewAudioVariants(t *testing.T) {
	ctx := WithAudio(t.Context())
	for _, tc := range []struct {
		name                        string
		pages                       []string
		hasFrames, hasAudio, silent bool
	}{
		{"joint", []string{mediaPage(`{"audio_status":"present","next_cursor":null}`, testFrame, testAudio)}, true, true, false},
		{"no track", []string{mediaPage(`{"has_audio":false,"audio_status":"no_audio_stream"}`, testFrame)}, true, false, true},
		{"only audio", []string{mediaPage("Audio [0s, 1s]", testAudio)}, false, true, false},
		{"pending before media", []string{mediaPage(`{"audio_status":"pending","next_cursor":"c"}`), mediaPage("done", testFrame, testAudio)}, true, true, false},
		{"legacy header", []string{mediaPage("0.000 next_cursor=page2", testFrame), mediaPage("done", testAudio)}, true, true, false},
		{"structured", []string{`{"structuredContent":{"next_cursor":"c"},"content":[` + testFrame + `]}`, mediaPage("done", testAudio)}, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := windowTransport(t, tc.pages...)
			w, err := newRemote(tr).View(ctx, "sediment://file_abc", 0, 1, 1)
			require.NoError(t, err)
			require.Equal(t, tc.hasFrames, len(w.Frames) > 0)
			require.Equal(t, tc.hasAudio, len(w.Audio) > 0)
			require.Equal(t, tc.silent, w.NoAudioStream)
		})
	}
	tr := windowTransport(t, mediaPage("irrelevant", testFrame, testAudio))
	w, err := newRemote(tr).View(t.Context(), "sediment://file_abc", 0, 1, 1)
	require.NoError(t, err)
	require.Empty(t, w.Audio)
	require.Equal(t, `["frames"]`, ojson.Get(tr.all()[2].Body, "params.arguments.modalities").Raw)
}

func TestViewRejectsInvalidMediaAndRefundsAllPages(t *testing.T) {
	more := mediaPage(`{"next_cursor":"private-token"}`, testFrame)
	var endless []string
	for i := range maxViewPages {
		endless = append(endless, mediaPage(fmt.Sprintf(`{"next_cursor":"page-%d"}`, i), testFrame))
	}
	for _, tc := range []struct {
		name   string
		pages  []string
		budget int
	}{
		{"joint budget", []string{more, mediaPage("done", testAudio)}, len(testFrameURL) + len(testAudioURL) - 1},
		{"repeated cursor", []string{more, more}, 0},
		{"page limit", endless, 0},
		{"malformed cursor", []string{mediaPage(`{"next_cursor":3}`, testFrame)}, 0},
		{"oversized cursor", []string{mediaPage(`{"next_cursor":"`+strings.Repeat("Z", maxCursorBytes+1)+`"}`, testFrame)}, 0},
		{"missing cursor", []string{mediaPage(`{"audio_status":"pending"}`, testFrame)}, 0},
		{"invalid base64", []string{more, mediaPage("done", strings.Replace(testAudio, "UklGRg==", "%%%%", 1))}, 0},
		{"bad mime", []string{more, mediaPage("done", strings.Replace(testAudio, "audio/wav", "text/html", 1))}, 0},
		{"error after frame", []string{more, `{"isError":true,"content":[{"type":"text","text":"private-token"}]}`}, 0},
		{"clip count", []string{mediaPage("done", strings.Split(strings.Repeat(testAudio+"|", maxAudioClips)+testAudio, "|")...)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewStore()
			lease := store.NewWorkingLease()
			defer lease.ReleaseAll()
			require.NoError(t, lease.AddMediaBytes(19))
			ctx := WithWorkingLease(WithAudio(t.Context()), lease)
			if tc.budget > 0 {
				ctx = WithMediaByteBudget(ctx, tc.budget)
			}
			tr := windowTransport(t, tc.pages...)
			got, err := newRemote(tr).View(ctx, "sediment://file_abc", 0, 1, 1)
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrNoVideoFrames)
			require.NotContains(t, err.Error(), "private-token")
			require.Empty(t, got)
			require.EqualValues(t, 19, store.WorkingUsed())
			require.Equal(t, http.MethodDelete, tr.all()[len(tr.all())-1].Method)
		})
	}
}

type audioViewer struct {
	fakeViewer
	window Window
}

func (v *audioViewer) View(_ context.Context, _ string, _, _, _ float64) (Window, error) {
	v.views++
	return v.window, nil
}

func TestVideoReadAudioReplay(t *testing.T) {
	viewer := &audioViewer{window: Window{Frames: []string{testFrameURL}, Audio: []string{testAudioURL}, End: 4.75, Duration: 4.75}}
	ctx := WithFile(WithAudio(t.Context()), "file-control", []byte("control"))
	moderated := 0
	ctx = WithFrameModerator(ctx, func(_ context.Context, frames []string) error {
		moderated++
		require.Equal(t, []string{testFrameURL}, frames)
		return nil
	})
	calls := 0
	out, err := runVideoFixture(ctx, []byte(requestBody), viewer, func(body []byte) ([]byte, error) {
		calls++
		req := ojson.ParseBytes(body)
		require.Contains(t, req.Get("tools.0.description").String(), "synchronized audio")
		if calls == 1 {
			return []byte(callBody), nil
		}
		require.Contains(t, req.Get("input.2.output").String(), "[0, 4.75)")
		require.Contains(t, req.Get("input.2.output").String(), "duration: 4.75 seconds")
		require.Contains(t, req.Get("input.2.output").String(), "audio")
		require.Equal(t, "input_image", req.Get("input.3.content.0.type").String())
		require.Equal(t, "input_audio", req.Get("input.3.content.1.type").String())
		require.Equal(t, testAudioURL, req.Get("input.3.content.1.audio_url").String())
		return []byte(answerBody), nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, moderated)
	require.Equal(t, 2, calls)
	require.Equal(t, `["frames","audio"]`, ojson.GetBytes(out, "output.0.modalities").Raw)
	require.Equal(t, 4.75, ojson.GetBytes(out, "output.0.end_seconds").Float())
	require.NotContains(t, string(out), "base64")
	require.NotContains(t, string(out), "sediment://")
}

func TestVideoReadMissingAudio(t *testing.T) {
	for _, tc := range []struct {
		name        string
		noTrack     bool
		want, avoid string
	}{
		{"video without a track", true, "no audio track", "No audio was returned"},
		{"audio unavailable in this window", false, "No audio was returned", "no audio track"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithFile(WithAudio(t.Context()), "file-control", []byte("control"))
			viewer := &audioViewer{window: Window{Frames: []string{testFrameURL}, NoAudioStream: tc.noTrack}}
			out, err := runVideoFixture(ctx, []byte(requestBody), viewer, func(body []byte) ([]byte, error) {
				if viewer.views == 0 {
					return []byte(callBody), nil
				}
				message := ojson.GetBytes(body, "input.2.output").String()
				require.Contains(t, message, tc.want)
				require.NotContains(t, message, tc.avoid)
				require.NotContains(t, string(body), "input_audio")
				return []byte(answerBody), nil
			})
			require.NoError(t, err)
			require.JSONEq(t, `["frames"]`, ojson.GetBytes(out, "output.0.modalities").Raw)
		})
	}
}

func TestVideoReadAudioIntegrity(t *testing.T) {
	ctx := WithFile(WithAudio(t.Context()), "file-control", []byte("control"))
	for _, op := range []string{"drop", "replace", "add", "file"} {
		t.Run(op, func(t *testing.T) {
			viewer := &audioViewer{window: Window{Frames: []string{testFrameURL}, Audio: []string{testAudioURL}}}
			_, err := Run(ctx, []byte(requestBody), viewer, func(body []byte, turn *Turn) ([]byte, error) {
				if viewer.views > 0 {
					doc := ojson.NewDoc(body)
					const part = "input.3.content.1"
					switch op {
					case "drop":
						require.NoError(t, doc.Delete(part))
					case "replace":
						require.NoError(t, doc.Set(part+".audio_url", "data:audio/wav;base64,ZmFrZQ=="))
					case "add":
						require.NoError(t, doc.SetRaw("input.3.content.-1", doc.Get(part).Raw))
					case "file":
						require.NoError(t, doc.Set(part+".file_id", "different-file"))
					}
					body = doc.Bytes()
				}
				if err := turn.Prepare(ctx, body); err != nil {
					return nil, err
				}
				if viewer.views > 0 {
					t.Fatal("tampered audio accepted")
				}
				return []byte(callBody), nil
			})
			var turnErr TurnError
			require.True(t, errors.As(err, &turnErr))
		})
	}
	mixed := strings.Replace(requestBody, `"content":[`, `"content":[{"type":"input_audio","file_id":"arbitrary"},`, 1)
	_, matched, err := Reference([]byte(mixed))
	require.True(t, matched)
	require.Error(t, err)
}
