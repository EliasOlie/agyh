package bridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/EliasOlie/agyh/internal/config"
)

// Transcriber converts an audio file on disk to plain text.
type Transcriber interface {
	Transcribe(ctx context.Context, path, mimeType string) (string, error)
}

var errNoTranscriber = errors.New("no transcription provider configured")

func isAudioFile(name, mimeType string) bool {
	if strings.HasPrefix(strings.ToLower(mimeType), "audio/") {
		return true
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".ogg", ".oga", ".opus", ".mp3", ".m4a", ".wav", ".flac", ".webm":
		return true
	}
	return false
}

type defaultTranscriber struct {
	cfg  config.Transcribe
	http *http.Client
}

func newDefaultTranscriber(cfg config.Transcribe) Transcriber {
	return &defaultTranscriber{
		cfg:  cfg,
		http: &http.Client{Timeout: 2 * time.Minute},
	}
}

func (t *defaultTranscriber) resolve() (provider, apiKey, model string, argv []string) {
	provider = strings.ToLower(strings.TrimSpace(t.cfg.Provider))
	apiKey = strings.TrimSpace(t.cfg.APIKey)
	model = strings.TrimSpace(t.cfg.Model)
	argv = t.cfg.Command

	if provider == "" {
		switch {
		case len(argv) > 0:
			provider = "command"
		case os.Getenv("GROQ_API_KEY") != "":
			provider = "groq"
		case os.Getenv("OPENAI_API_KEY") != "":
			provider = "openai"
		case os.Getenv("GEMINI_API_KEY") != "" || os.Getenv("GOOGLE_API_KEY") != "":
			provider = "gemini"
		case lookPath("whisper"):
			provider = "command"
			argv = []string{"whisper", "{file}", "--output_format", "txt", "--output_dir", "/tmp"}
		}
	}
	if apiKey == "" {
		switch provider {
		case "groq":
			apiKey = os.Getenv("GROQ_API_KEY")
		case "openai":
			apiKey = os.Getenv("OPENAI_API_KEY")
		case "gemini":
			apiKey = os.Getenv("GEMINI_API_KEY")
			if apiKey == "" {
				apiKey = os.Getenv("GOOGLE_API_KEY")
			}
		}
	}
	return provider, apiKey, model, argv
}

func lookPath(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func (t *defaultTranscriber) Transcribe(ctx context.Context, path, mimeType string) (string, error) {
	provider, apiKey, mdl, argv := t.resolve()
	switch provider {
	case "":
		return "", errNoTranscriber
	case "groq":
		if apiKey == "" {
			return "", errors.New("GROQ_API_KEY not set")
		}
		if mdl == "" {
			mdl = "whisper-large-v3-turbo"
		}
		return t.transcribeOpenAICompat(ctx, "https://api.groq.com/openai/v1/audio/transcriptions", apiKey, mdl, path)
	case "openai":
		if apiKey == "" {
			return "", errors.New("OPENAI_API_KEY not set")
		}
		if mdl == "" {
			mdl = "whisper-1"
		}
		return t.transcribeOpenAICompat(ctx, "https://api.openai.com/v1/audio/transcriptions", apiKey, mdl, path)
	case "gemini":
		if apiKey == "" {
			return "", errors.New("GEMINI_API_KEY not set")
		}
		if mdl == "" {
			mdl = "gemini-2.5-flash"
		}
		return t.transcribeGemini(ctx, apiKey, mdl, path, mimeType)
	case "command":
		if len(argv) == 0 {
			return "", errors.New("transcribe.command is empty")
		}
		return transcribeCommand(ctx, argv, path)
	default:
		return "", fmt.Errorf("unknown transcribe provider %q", provider)
	}
}

func (t *defaultTranscriber) transcribeOpenAICompat(ctx context.Context, endpoint, apiKey, mdl, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filepath.Base(path))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(fw, f); err != nil {
		return "", err
	}
	_ = mw.WriteField("model", mdl)
	_ = mw.WriteField("response_format", "text")
	if t.cfg.Language != "" {
		_ = mw.WriteField("language", t.cfg.Language)
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := t.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("transcription HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return strings.TrimSpace(string(raw)), nil
}

func (t *defaultTranscriber) transcribeGemini(ctx context.Context, apiKey, mdl, path, mimeType string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if mimeType == "" || mimeType == "application/octet-stream" {
		mimeType = "audio/ogg"
	}
	payload := map[string]any{
		"contents": []map[string]any{{
			"parts": []map[string]any{
				{"text": "Transcribe this audio accurately. Return only the transcription text, with no preamble or quotes."},
				{"inlineData": map[string]string{
					"mimeType": mimeType,
					"data":     base64.StdEncoding.EncodeToString(data),
				}},
			},
		}},
	}
	rawBody, _ := json.Marshal(payload)
	url := fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent?key=%s", mdl, apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawBody))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gemini transcription HTTP %d", resp.StatusCode)
	}
	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if len(out.Candidates) == 0 || len(out.Candidates[0].Content.Parts) == 0 {
		return "", errors.New("empty transcription response")
	}
	return strings.TrimSpace(out.Candidates[0].Content.Parts[0].Text), nil
}

func transcribeCommand(ctx context.Context, tmpl []string, path string) (string, error) {
	argv := make([]string, len(tmpl))
	for i, a := range tmpl {
		argv[i] = strings.ReplaceAll(a, "{file}", path)
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var out bytes.Buffer
	cmd.Stdout = &out
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w (%s)", argv[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(out.String()), nil
}
