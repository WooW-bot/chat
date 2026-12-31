package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/livekit/protocol/auth"
	"github.com/openimsdk/tools/log"
)

type egressConfig struct {
	apiURL   string
	apiKey   string
	secret   string
	rtmpBase string
	hlsBase  string
}

func loadEgressConfig() (egressConfig, bool) {
	cfg := egressConfig{
		apiURL:   strings.TrimRight(strings.TrimSpace(os.Getenv("LIVEKIT_API_URL")), "/"),
		apiKey:   strings.TrimSpace(os.Getenv("LIVEKIT_API_KEY")),
		secret:   strings.TrimSpace(os.Getenv("LIVEKIT_API_SECRET")),
		rtmpBase: strings.TrimRight(strings.TrimSpace(os.Getenv("LIVE_RTMP_PUSH_BASE")), "/"),
		hlsBase:  strings.TrimRight(strings.TrimSpace(os.Getenv("LIVE_HLS_PLAY_BASE")), "/"),
	}
	if cfg.apiURL == "" || cfg.apiKey == "" || cfg.secret == "" || cfg.rtmpBase == "" || cfg.hlsBase == "" {
		return cfg, false
	}
	return cfg, true
}

func buildEgressAuthToken(apiKey, secret string) (string, error) {
	at := auth.NewAccessToken(apiKey, secret).
		SetValidFor(5 * time.Minute).
		AddGrant(&auth.VideoGrant{RoomRecord: true})
	return at.ToJWT()
}

// startLiveCourseEgress asks LiveKit Egress to composite the room and push it
// as RTMP to SRS (dev) or Tencent/Alibaba Cloud Live (prod).
// Returns (egressID, hlsPlayURL, err).
func startLiveCourseEgress(ctx context.Context, cfg egressConfig, meetingID string) (string, string, error) {
	jwt, err := buildEgressAuthToken(cfg.apiKey, cfg.secret)
	if err != nil {
		return "", "", err
	}
	rtmpURL := fmt.Sprintf("%s/%s", cfg.rtmpBase, meetingID)
	hlsURL := fmt.Sprintf("%s/%s.m3u8", cfg.hlsBase, meetingID)

	payload := map[string]any{
		"room_name": meetingID,
		"stream_outputs": []map[string]any{
			{
				"protocol": "RTMP",
				"urls":     []string{rtmpURL},
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", "", err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(
		reqCtx,
		http.MethodPost,
		cfg.apiURL+"/twirp/livekit.Egress/StartRoomCompositeEgress",
		bytes.NewReader(body),
	)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+jwt)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("egress start failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		EgressID string `json:"egress_id"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", "", err
	}
	return parsed.EgressID, hlsURL, nil
}

// stopLiveCourseEgress stops an active LiveKit Egress RTMP bypass push so the
// upstream CDN/SRS stream terminates immediately when the host ends the live.
func stopLiveCourseEgress(cfg egressConfig, egressID string) {
	if egressID == "" {
		return
	}
	jwt, err := buildEgressAuthToken(cfg.apiKey, cfg.secret)
	if err != nil {
		log.ZError(context.Background(), "egress stop jwt error", err, "egressID", egressID)
		return
	}
	body, _ := json.Marshal(map[string]any{"egress_id": egressID})
	reqCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(
		reqCtx,
		http.MethodPost,
		cfg.apiURL+"/twirp/livekit.Egress/StopEgress",
		bytes.NewReader(body),
	)
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+jwt)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.ZError(context.Background(), "egress stop request failed", err, "egressID", egressID)
		return
	}
	_ = resp.Body.Close()
}
