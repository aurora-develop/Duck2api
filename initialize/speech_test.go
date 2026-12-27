package initialize

import (
	"aurora/httpclient"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"
)

func TestLiveSessionRequest(t *testing.T) {
	for voice, want := range map[string]string{"": "voice-1", " Alloy ": "voice-1", "voice-2": "voice-2"} {
		payload, err := json.Marshal(newLiveSessionRequest("v=0\r\n", voice))
		if err != nil {
			t.Fatal(err)
		}
		if string(payload) != `{"sdp":"v=0\r\n","session":{"voice":"`+want+`"}}` {
			t.Errorf("voice %q: got %s", voice, payload)
		}
	}
	get, post := liveHeaders(httpclient.GET), liveHeaders(httpclient.POST)
	if get["content-type"] != "" || get["origin"] != "" || get["accept"] != "*/*" {
		t.Errorf("unexpected ICE headers: %v", get)
	}
	if post["content-type"] != "application/json" || post["origin"] != "https://duck.ai" || post["accept"] != "*/*" {
		t.Errorf("unexpected session headers: %v", post)
	}
}

func TestLiveSessionResponses(t *testing.T) {
	servers, err := decodeICEServers(strings.NewReader(`{"iceServers":[{"urls":["stun:example.org:3478"]}]}`))
	if err != nil || len(servers) != 1 || len(servers[0].URLs) != 1 || servers[0].URLs[0] != "stun:example.org:3478" {
		t.Fatalf("ICE decode: %v, %v", servers, err)
	}
	if _, err := decodeICEServers(strings.NewReader(`{"iceServers":[]}`)); err == nil {
		t.Fatal("accepted empty ICE list")
	}
	base := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"
	answer := base + "m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n"
	if got, err := decodeSDPAnswer([]byte(answer)); err != nil || got != answer {
		t.Fatalf("SDP decode: %q, %v", got, err)
	}
	for _, invalid := range []string{"{}", base, strings.Replace(answer, "audio 9", "audio 0", 1)} {
		if _, err := decodeSDPAnswer([]byte(invalid)); err == nil {
			t.Errorf("accepted invalid SDP %q", invalid)
		}
	}
}

func TestSpeechCaptureTrailingAudio(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		capture := newSpeechCapture()
		first := bytes.Repeat([]byte{1}, 255)
		last := []byte{0xf8, 0xff, 0xfe}
		go func() {
			capture.packets <- &rtp.Packet{Payload: first}
			capture.receiveControl(webrtc.DataChannelMessage{Data: []byte(`{"type":"response.done","response":{"status":"completed"}}`)})
			time.Sleep(700 * time.Millisecond)
			capture.receiveControl(webrtc.DataChannelMessage{Data: []byte(`{"type":"output_audio_buffer.stopped"}`)})
			time.Sleep(100 * time.Millisecond)
			capture.packets <- &rtp.Packet{Payload: last}
		}()
		data, err := capture.collect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		src := bytes.NewReader(data)
		reader, _, err := oggreader.NewWith(src)
		if err != nil {
			t.Fatal(err)
		}
		if tags, _, err := reader.ParseNextPage(); err != nil || !bytes.HasPrefix(tags, []byte("OpusTags")) {
			t.Fatalf("OpusTags: %v", err)
		}
		start := len(data) - src.Len()
		frame, page, err := reader.ParseNextPage()
		if err != nil || !bytes.Equal(frame, first) || page.GranulePosition != 960 || !bytes.Equal(data[start+26:start+29], []byte{2, 255, 0}) {
			t.Fatalf("invalid 255-byte Ogg page: %v", err)
		}
		start = len(data) - src.Len()
		frame, page, err = reader.ParseNextPage()
		if err != nil || !bytes.Equal(frame, last) || page.GranulePosition != 1920 || data[start+5]&4 == 0 || src.Len() != 0 {
			t.Fatalf("invalid last Ogg page: %v", err)
		}
	})
}

func TestSpeechCaptureIdleAfterDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		capture := newSpeechCapture()
		start := time.Now()
		go func() {
			capture.packets <- &rtp.Packet{Payload: []byte{0xf8, 0xff, 0xfe}}
			capture.receiveControl(webrtc.DataChannelMessage{Data: []byte(`{"type":"transcript.delta","delta":"response.done"}`)})
			time.Sleep(3 * time.Second)
			capture.receiveControl(webrtc.DataChannelMessage{Data: []byte(`{"type":"response.done"}`)})
			capture.receiveControl(webrtc.DataChannelMessage{Data: []byte(`{"type":"output_audio_buffer.started"}`)})
		}()
		if _, err := capture.collect(t.Context()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 5*time.Second {
			t.Fatalf("capture ended after %v", elapsed)
		}
	})
}

func TestSpeechCaptureErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, raw := range []string{`{"type":"error"}`, `{"type":"response.done","response":{"status":"failed"}}`, `{"type":"output_audio_buffer.stopped"}`} {
			capture := newSpeechCapture()
			capture.receiveControl(webrtc.DataChannelMessage{Data: []byte(raw)})
			start := time.Now()
			if data, err := capture.collect(t.Context()); err == nil || len(data) > 0 || time.Since(start) > time.Second {
				t.Errorf("unexpected result for %s: %d bytes, %v", raw, len(data), err)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := newSpeechCapture().collect(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("cancel: %v", err)
		}
	})
}
