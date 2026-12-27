package initialize

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type liveEvent struct {
	Type     string `json:"type"`
	Response struct {
		Status string `json:"status"`
	} `json:"response"`
}

type speechCapture struct {
	packets chan *rtp.Packet
	events  chan liveEvent
	failure chan error
}

func newSpeechCapture() *speechCapture {
	return &speechCapture{
		packets: make(chan *rtp.Packet, 128),
		events:  make(chan liveEvent, 16),
		failure: make(chan error, 1),
	}
}

func (capture *speechCapture) fail(err error) {
	select {
	case capture.failure <- err:
	default:
	}
}

func (capture *speechCapture) receiveControl(message webrtc.DataChannelMessage) {
	var event liveEvent
	if json.Unmarshal(message.Data, &event) != nil {
		return
	}
	switch event.Type {
	case "output_audio_buffer.started", "output_audio_buffer.stopped", "output_audio_buffer.cleared", "response.done", "error":
		select {
		case capture.events <- event:
		default:
			capture.fail(errors.New("too many voice control events"))
		}
	}
}

func (capture *speechCapture) receiveTrack(ctx context.Context, track *webrtc.TrackRemote) {
	if track.Kind() != webrtc.RTPCodecTypeAudio {
		return
	}
	if !strings.EqualFold(track.Codec().MimeType, webrtc.MimeTypeOpus) {
		capture.fail(errors.New("expected an Opus audio track"))
		return
	}
	for {
		packet, _, err := track.ReadRTP()
		if err != nil {
			return
		}
		if len(packet.Payload) == 0 {
			continue
		}
		select {
		case capture.packets <- packet:
		case <-ctx.Done():
			return
		}
	}
}

func (capture *speechCapture) collect(ctx context.Context) ([]byte, error) {
	const trailing = 500 * time.Millisecond
	const idleAfterDone = 2 * time.Second
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	quiet := time.NewTimer(trailing)
	quiet.Stop()
	defer quiet.Stop()
	var packets []*rtp.Packet
	var generated, stopped bool
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-capture.failure:
			return nil, err
		case <-deadline.C:
			return nil, errors.New("voice session timed out waiting for audio")
		case packet := <-capture.packets:
			packets = append(packets, packet)
			if len(packets) == 1 {
				deadline.Reset(2 * time.Minute)
			}
			if generated && !stopped {
				quiet.Reset(idleAfterDone)
			}
		case event := <-capture.events:
			switch event.Type {
			case "error", "output_audio_buffer.cleared":
				return nil, errors.New("voice output interrupted")
			case "output_audio_buffer.started":
				stopped = false
				if generated && len(packets) > 0 {
					quiet.Reset(idleAfterDone)
				} else {
					quiet.Stop()
				}
			case "response.done":
				if status := event.Response.Status; status != "" && status != "completed" {
					return nil, errors.New("voice response did not complete")
				}
				generated = true
				if !stopped && len(packets) > 0 {
					quiet.Reset(idleAfterDone)
				}
			case "output_audio_buffer.stopped":
				stopped = true
				quiet.Reset(trailing)
			}
		case <-quiet.C:
			if len(packets) == 0 {
				return nil, errors.New("voice session returned empty audio")
			}
			return wrapOpusInOGG(packets), nil
		}
	}
}
