package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// TTS: server-side proxy to ElevenLabs so the API key stays off the client.
// Voice "George" (warm British male) + low-latency turbo model, matching the
// old Python /ace/tts. Returns audio/mpeg on success, or 503 so the UI falls
// back to the browser's speechSynthesis voice.

const (
	elevenVoice = "JBFqnCBsd6RMkjVDRZzb" // George — British
	elevenModel = "eleven_turbo_v2_5"
)

func (s *Server) tts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	text := strings.TrimSpace(req.Text)
	if text == "" {
		http.Error(w, "text required", 400)
		return
	}
	if len(text) > 5000 {
		text = text[:5000]
	}
	key := elevenKey()
	if key == "" {
		http.Error(w, "no TTS provider configured", http.StatusServiceUnavailable)
		return
	}
	body, _ := json.Marshal(map[string]any{
		"text":     text,
		"model_id": elevenModel,
		"voice_settings": map[string]any{
			"stability": 0.4, "similarity_boost": 0.8, "style": 0.15,
		},
	})
	req2, _ := http.NewRequest("POST",
		"https://api.elevenlabs.io/v1/text-to-speech/"+elevenVoice+"?output_format=mp3_44100_128",
		bytes.NewReader(body))
	req2.Header.Set("xi-api-key", key)
	req2.Header.Set("content-type", "application/json")
	req2.Header.Set("accept", "audio/mpeg")

	cl := &http.Client{Timeout: 45 * time.Second}
	resp, err := cl.Do(req2)
	if err != nil {
		http.Error(w, "tts upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		http.Error(w, "elevenlabs "+resp.Status+": "+string(msg), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Cache-Control", "no-store")
	io.Copy(w, resp.Body)
}

// elevenKey resolves the ElevenLabs key from env (set on the server via the
// systemd EnvironmentFile) or, for local dev, ~/creator-os/.env.
func elevenKey() string {
	for _, k := range []string{"AMP_ELEVEN_KEY", "ELEVENLABS_API_KEY", "ELEVEN_KEY"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	f, err := os.Open(os.ExpandEnv("$HOME/creator-os/.env"))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "ELEVENLABS_API_KEY=") {
			return strings.Trim(strings.TrimPrefix(line, "ELEVENLABS_API_KEY="), `"'`)
		}
	}
	return ""
}
