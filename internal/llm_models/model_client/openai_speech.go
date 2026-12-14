package model_client

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// StepTTSDefaultVoices 对齐 MaiBot STEP_TTS_DEFAULT_VOICES
var StepTTSDefaultVoices = map[string]string{
	"stepaudio-3-tts":   "zixinnansheng",
	"stepaudio-2.5-tts": "zixinnansheng",
	"step-tts-2":        "zixinnansheng",
	"step-tts-mini":     "cixingnansheng",
}

type openAISpeechSynthesizer struct {
	client *chatCompletionsClient
}

func (s *openAISpeechSynthesizer) SynthesizeSpeech(ctx context.Context, text string, voiceID string) (SpeechAudio, error) {
	if s == nil || s.client == nil {
		return SpeechAudio{}, fmt.Errorf("OpenAI 语音合成客户端未初始化")
	}
	model := strings.TrimSpace(s.client.model)
	text = strings.TrimSpace(text)
	voiceID = strings.TrimSpace(voiceID)
	extra := imageExtraParams(s.client.cfg.ExtraParams)
	customPath, err := normalizeRelativeEndpoint(extra["tts_path"], "tts_path")
	if err != nil {
		return SpeechAudio{}, err
	}
	template, ok := extra["tts_body"].(map[string]any)
	if extra["tts_body"] != nil && !ok {
		return SpeechAudio{}, fmt.Errorf("tts_body 必须是对象")
	}
	protocol := "openai"
	if raw := extra["tts_protocol"]; raw != nil {
		name, ok := raw.(string)
		if !ok || strings.TrimSpace(name) == "" {
			return SpeechAudio{}, fmt.Errorf("tts_protocol 必须是非空字符串")
		}
		protocol = strings.ToLower(strings.TrimSpace(name))
	} else if customPath == "" && template == nil {
		if model == "deepseek-tts" {
			protocol = "deepseek"
		} else if StepTTSDefaultVoices[model] != "" {
			protocol = "stepfun"
		}
	}
	explicitVoice := voiceID != "" || extra["voice_id"] != nil
	if voiceID == "" && explicitVoice {
		voiceID, ok = extra["voice_id"].(string)
		if !ok {
			return SpeechAudio{}, fmt.Errorf("voice_id 必须是字符串")
		}
	}
	endpoint := "/audio/speech"
	switch protocol {
	case "deepseek":
		endpoint = "/tools/tts"
		if !explicitVoice && model == "deepseek-tts" {
			voiceID = "stella"
		}
		if (template == nil || explicitVoice) && voiceID != "stella" && voiceID != "tide" {
			return SpeechAudio{}, fmt.Errorf("未知的 DeepSeek TTS 音色：%s", voiceID)
		}
	case "stepfun":
		if !explicitVoice {
			voiceID = StepTTSDefaultVoices[model]
		}
		if n := utf8.RuneCountInString(text); n < 1 || n > 1000 {
			return SpeechAudio{}, fmt.Errorf("Step 单次合成支持 1 至 1000 个字符")
		}
	case "openai":
	default:
		return SpeechAudio{}, fmt.Errorf("未知的 TTS 协议: %s", protocol)
	}
	if customPath != "" {
		endpoint = customPath
	} else if protocol != "openai" {
		base, err := url.Parse(s.client.baseURL)
		if err != nil {
			return SpeechAudio{}, err
		}
		if !strings.HasSuffix(strings.TrimRight(base.Path, "/"), "/v1") {
			endpoint = "/v1" + endpoint
		}
	}
	stripASRForeignExtraKeys(extra)
	delete(extra, "asr_protocol")
	delete(extra, "audio_transcription_path")
	overrides, err := splitOpenAIRequestOverrides(extra)
	if err != nil {
		return SpeechAudio{}, err
	}
	body := overrides.Body
	if template != nil {
		values := map[string]string{"text": text, "voice_id": voiceID, "model": model}
		for key, value := range template {
			body[key] = renderImageEmbeddingTemplate(value, values)
		}
	} else if strings.TrimSpace(voiceID) == "" {
		return SpeechAudio{}, fmt.Errorf("请为语音合成模型指定音色（voice_id）")
	} else if protocol == "deepseek" {
		body["text"], body["voice_id"] = text, voiceID
		if _, ok := body["format"]; !ok {
			body["format"] = "wav"
		}
	} else {
		body["model"], body["input"], body["voice"] = model, text, voiceID
		if _, ok := body["response_format"]; !ok {
			body["response_format"] = "wav"
		}
	}
	format, ok := body["response_format"]
	if !ok {
		format = body["format"]
	}
	if format == nil {
		format = "wav"
	}
	mediaType := map[string]string{"wav": "audio/wav", "mp3": "audio/mpeg", "ogg": "audio/ogg", "opus": "audio/ogg", "flac": "audio/flac", "aac": "audio/aac", "pcm": "audio/pcm"}[strings.ToLower(strings.TrimSpace(fmt.Sprint(format)))]
	if mediaType == "" {
		return SpeechAudio{}, fmt.Errorf("不支持的语音合成格式: %v", format)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return SpeechAudio{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.client.baseURL, "/")+endpoint, bytes.NewReader(payload))
	if err != nil {
		return SpeechAudio{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", mediaType)
	if s.client.apiKey != "" {
		req.Header.Set(authorizationHeader, "Bearer "+s.client.apiKey)
	}
	for key, value := range overrides.Headers {
		req.Header.Set(key, value)
	}
	query := req.URL.Query()
	for key, value := range overrides.Query {
		query.Set(key, pythonString(value))
	}
	req.URL.RawQuery = query.Encode()
	resp, err := s.client.httpClient.Do(req)
	if err != nil {
		return SpeechAudio{}, &NetworkError{Message: err.Error(), Err: err}
	}
	defer resp.Body.Close()
	audio, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return SpeechAudio{}, err
	}
	if resp.StatusCode >= 400 {
		return SpeechAudio{}, chatCompletionsHTTPError(resp.StatusCode, audio, resp.Header)
	}
	if mediaType != "audio/wav" {
		if len(audio) == 0 {
			return SpeechAudio{}, &ParseError{Message: fmt.Sprintf("%s 未返回有效的音频数据", model)}
		}
		return SpeechAudio{Data: audio, MediaType: mediaType}, nil
	}
	if len(audio) <= 44 || !bytes.HasPrefix(audio, []byte("RIFF")) || !bytes.Equal(audio[8:12], []byte("WAVE")) {
		return SpeechAudio{}, &ParseError{Message: fmt.Sprintf("%s 未返回有效的 WAV 音频", model)}
	}
	declaredSize := int(binary.LittleEndian.Uint32(audio[4:8]))
	if declaredSize != 0xFFFFFFFF && declaredSize+8 > len(audio) {
		return SpeechAudio{}, &ParseError{Message: fmt.Sprintf("%s 返回的 WAV 音频不完整", model)}
	}
	return SpeechAudio{Data: audio, MediaType: "audio/wav"}, nil
}
