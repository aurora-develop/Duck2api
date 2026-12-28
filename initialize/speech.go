package initialize

import (
	"aurora/httpclient"
	"aurora/httpclient/bogdanfinn"
	"aurora/internal/duckgo"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// SpeechRequest is the OpenAI-compatible request for /v1/audio/speech
type SpeechRequest struct {
	Model          string  `json:"model"`
	Input          string  `json:"input"`
	Voice          string  `json:"voice,omitempty"`
	ResponseFormat string  `json:"response_format,omitempty"`
	Speed          float64 `json:"speed,omitempty"`
}

type ICEServerResponse struct {
	ICEServers []webrtc.ICEServer `json:"iceServers"`
}

type liveSessionRequest struct {
	SDP     string             `json:"sdp"`
	Session liveSessionOptions `json:"session"`
}

type liveSessionOptions struct {
	Voice string `json:"voice"`
}

func newLiveSessionRequest(sdp, voice string) liveSessionRequest {
	voice = strings.TrimSpace(voice)
	if voice == "" || strings.EqualFold(voice, "alloy") {
		voice = "voice-1"
	}
	return liveSessionRequest{SDP: sdp, Session: liveSessionOptions{Voice: voice}}
}

func (h *Handler) audioSpeech(c *gin.Context) {
	var req SpeechRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": gin.H{
			"message": "Request must be proper JSON",
			"type":    "invalid_request_error",
			"code":    err.Error(),
		}})
		return
	}

	if req.Input == "" {
		c.JSON(400, gin.H{"error": gin.H{
			"message": "input is required",
			"type":    "invalid_request_error",
			"param":   "input",
		}})
		return
	}

	if req.Model == "" {
		req.Model = "tts-1"
	}
	if req.ResponseFormat == "" {
		req.ResponseFormat = "mp3"
	}

	log.Printf("[TTS] Request: input=%d chars, voice=%s, format=%s", len(req.Input), req.Voice, req.ResponseFormat)

	audioData, err := h.generateSpeechWebRTC(c.Request.Context(), req.Input, req.Voice)
	if err != nil {
		log.Printf("[TTS] Error: %v", err)
		c.JSON(500, gin.H{"error": gin.H{
			"message": fmt.Sprintf("TTS failed: %v", err),
			"type":    "internal_server_error",
		}})
		return
	}

	// Convert to requested format using FFmpeg
	if req.ResponseFormat != "ogg" && req.ResponseFormat != "opus" {
		converted, err := convertAudio(audioData, req.ResponseFormat)
		if err != nil {
			log.Printf("[TTS] FFmpeg conversion failed (%v), returning OGG", err)
			// Fallback to OGG
			c.Header("Content-Type", "audio/ogg")
			c.Data(200, "audio/ogg", audioData)
			return
		}
		audioData = converted
	}

	contentType := "audio/mpeg"
	switch req.ResponseFormat {
	case "mp3":
		contentType = "audio/mpeg"
	case "opus":
		contentType = "audio/ogg"
	case "wav":
		contentType = "audio/wav"
	case "pcm":
		contentType = "audio/pcm"
	case "flac":
		contentType = "audio/flac"
	case "aac":
		contentType = "audio/aac"
	case "ogg":
		contentType = "audio/ogg"
	}

	c.Header("Content-Type", contentType)
	c.Data(200, contentType, audioData)
}

func (h *Handler) generateSpeechWebRTC(ctx context.Context, text string, voice string) ([]byte, error) {
	proxyUrl := h.proxy.GetProxyIP()
	client := bogdanfinn.NewStdClient()
	if proxyUrl != "" {
		if err := client.SetProxy(proxyUrl); err != nil {
			return nil, fmt.Errorf("configure voice proxy: %w", err)
		}
	}

	iceServers, err := h.getICEServers(client, proxyUrl)
	if err != nil {
		return nil, fmt.Errorf("failed to get ICE servers: %w", err)
	}
	log.Printf("[TTS] Got %d ICE servers", len(iceServers))

	config := webrtc.Configuration{
		ICEServers:         iceServers,
		ICETransportPolicy: webrtc.ICETransportPolicyRelay,
	}

	peerConnection, err := webrtc.NewPeerConnection(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create peer connection: %w", err)
	}
	defer peerConnection.Close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	capture := newSpeechCapture()
	peerConnection.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		capture.receiveTrack(ctx, track)
	})
	peerConnection.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		if state == webrtc.ICEConnectionStateFailed {
			capture.fail(errors.New("voice ICE connection failed"))
		}
	})

	dc, err := peerConnection.CreateDataChannel("duckai-voice-session", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create data channel: %w", err)
	}
	dc.OnMessage(capture.receiveControl)
	dc.OnError(capture.fail)
	dc.OnOpen(func() {
		msg := map[string]interface{}{
			"type": "conversation.item.create",
			"item": map[string]interface{}{
				"type": "message",
				"role": "user",
				"content": []map[string]interface{}{
					{"type": "input_text", "text": text},
				},
			},
		}
		data, _ := json.Marshal(msg)
		if err := dc.SendText(string(data)); err != nil {
			capture.fail(err)
			return
		}
		if err := dc.SendText(`{"type":"response.create"}`); err != nil {
			capture.fail(err)
		}
	})

	opusTrack, err := webrtc.NewTrackLocalStaticRTP(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus},
		"audio", "duck2api-tts",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create track: %w", err)
	}
	if _, err = peerConnection.AddTrack(opusTrack); err != nil {
		return nil, fmt.Errorf("failed to add track: %w", err)
	}

	offer, err := peerConnection.CreateOffer(nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create offer: %w", err)
	}

	if err = peerConnection.SetLocalDescription(offer); err != nil {
		return nil, fmt.Errorf("failed to set local description: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sdpAnswer, err := h.sendSDPOffer(client, proxyUrl, newLiveSessionRequest(offer.SDP, voice))
	if err != nil {
		return nil, fmt.Errorf("failed to send SDP offer: %w", err)
	}
	log.Printf("[TTS] Got SDP answer, length: %d", len(sdpAnswer))

	err = peerConnection.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  sdpAnswer,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to set remote description: %w", err)
	}

	return capture.collect(ctx)
}

func liveHeaders(method httpclient.HttpMethod) httpclient.AuroraHeaders {
	header := httpclient.AuroraHeaders{
		"accept":          "*/*",
		"accept-language": duckgo.AcceptLanguage,
		"priority":        "u=1, i",
	}
	if method == httpclient.POST {
		header.Set("content-type", "application/json")
		header.Set("origin", "https://duck.ai")
	}
	return header
}

func (h *Handler) getICEServers(client httpclient.AuroraHttpClient, proxyUrl string) ([]webrtc.ICEServer, error) {
	token, err := duckgo.InitXVQD(client, proxyUrl)
	if err != nil {
		return nil, err
	}

	header := liveHeaders(httpclient.GET)
	header.Set("referer", "https://duck.ai/")
	header.Set("user-agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36")
	header.Set("x-vqd-hash-1", token)
	header.Set("x-ddg-journey-id", duckgo.RandomHex(16))
	header.Set("x-fe-signals", duckgo.CreateFESignals())
	if feVersion, err := duckgo.InitFEVersion(client, ""); err == nil && feVersion != "" {
		header.Set("x-fe-version", feVersion)
	}

	resp, err := client.Request(httpclient.GET, "https://duck.ai/duckchat/v1/ice-servers", header, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	duckgo.StoreVQDChallenge(proxyUrl, resp.Header.Get("x-vqd-hash-1"))

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("ICE servers returned %d", resp.StatusCode)
	}
	return decodeICEServers(resp.Body)
}

func decodeICEServers(body io.Reader) ([]webrtc.ICEServer, error) {
	var result ICEServerResponse
	if err := json.NewDecoder(io.LimitReader(body, 1<<20)).Decode(&result); err != nil {
		return nil, err
	}
	if len(result.ICEServers) == 0 {
		return nil, errors.New("voice session returned no ICE servers")
	}
	return result.ICEServers, nil
}

func (h *Handler) sendSDPOffer(client httpclient.AuroraHttpClient, proxyUrl string, request liveSessionRequest) (string, error) {
	payload, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	// Retry loop for VQD challenge
	maxRetries := 3
	for i := 0; i <= maxRetries; i++ {
		token, err := duckgo.InitXVQD(client, proxyUrl)
		if err != nil {
			return "", err
		}

		header := liveHeaders(httpclient.POST)
		header.Set("referer", "https://duck.ai/")
		header.Set("user-agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36")
		header.Set("x-vqd-hash-1", token)
		header.Set("x-ddg-journey-id", duckgo.RandomHex(16))
		header.Set("x-fe-signals", duckgo.CreateFESignals())
		if feVersion, err := duckgo.InitFEVersion(client, ""); err == nil && feVersion != "" {
			header.Set("x-fe-version", feVersion)
		}

		resp, err := client.Request(httpclient.POST, "https://duck.ai/duckchat/v1/session", header, nil, bytes.NewReader(payload))
		if err != nil {
			return "", err
		}
		duckgo.StoreVQDChallenge(proxyUrl, resp.Header.Get("x-vqd-hash-1"))

		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return "", err
		}

		// Handle 418 (challenge) - reset VQD and retry
		if resp.StatusCode == 418 || resp.StatusCode == 429 {
			log.Printf("[TTS] Session got %d, retrying (attempt %d/%d)", resp.StatusCode, i+1, maxRetries)
			duckgo.ResetXVQD()
			duckgo.StoreVQDChallenge(proxyUrl, resp.Header.Get("x-vqd-hash-1"))
			continue
		}

		if resp.StatusCode != 200 {
			return "", fmt.Errorf("session returned %d", resp.StatusCode)
		}

		return decodeSDPAnswer(body)
	}

	return "", fmt.Errorf("session failed after %d retries", maxRetries)
}

func wrapOpusInOGG(packets []*rtp.Packet) []byte {
	ogg := newOGGWriter(0x12345678)
	for index, pkt := range packets {
		ogg.writeOpusFrame(pkt.Payload, index == len(packets)-1)
	}
	return ogg.bytes()
}

func decodeSDPAnswer(body []byte) (string, error) {
	answer := webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(body)}
	parsed, err := answer.Unmarshal()
	if err != nil {
		return "", errors.New("invalid voice SDP answer")
	}
	var audio, channel bool
	for _, media := range parsed.MediaDescriptions {
		if media.MediaName.Port.Value == 0 {
			continue
		}
		switch media.MediaName.Media {
		case "audio":
			audio = true
		case "application":
			channel = true
		}
	}
	if !audio || !channel {
		return "", errors.New("voice SDP answer requires audio and data channel")
	}
	return answer.SDP, nil
}

// convertAudio converts OGG/Opus to the target format using FFmpeg
func convertAudio(oggData []byte, format string) ([]byte, error) {
	args := []string{"-i", "pipe:0"} // input from stdin

	switch format {
	case "mp3":
		args = append(args, "-c:a", "libmp3lame", "-b:a", "128k", "-f", "mp3")
	case "wav":
		args = append(args, "-c:a", "pcm_s16le", "-ar", "24000", "-f", "wav")
	case "flac":
		args = append(args, "-c:a", "flac", "-f", "flac")
	case "aac":
		args = append(args, "-c:a", "aac", "-b:a", "128k", "-f", "adts")
	case "pcm":
		args = append(args, "-c:a", "pcm_s16le", "-ar", "24000", "-f", "s16le")
	default:
		args = append(args, "-c:a", "libmp3lame", "-b:a", "128k", "-f", "mp3")
	}

	args = append(args, "pipe:1") // output to stdout

	cmd := exec.Command("ffmpeg", args...)
	cmd.Stdin = bytes.NewReader(oggData)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg error: %v, stderr: %s", err, stderr.String())
	}

	if stdout.Len() == 0 {
		return nil, fmt.Errorf("ffmpeg produced no output, stderr: %s", stderr.String())
	}

	log.Printf("[TTS] Converted OGG → %s: %d bytes", format, stdout.Len())
	return stdout.Bytes(), nil
}
