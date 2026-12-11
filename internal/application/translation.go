package application

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cat3399/pi-go/internal/app"
	"github.com/cat3399/pi-go/internal/translation"
)

func (s *Service) translationEnvMap() map[string]string {
	source := s.production.Environment
	if source == nil {
		source = os.Environ()
	}
	env := make(map[string]string, len(source))
	for _, entry := range source {
		if key, value, ok := strings.Cut(entry, "="); ok {
			env[key] = value
		}
	}
	return env
}

func (s *Service) newTranslator() translation.Translator {
	return translation.Translator{
		HTTP: s.translationHTTP,
		Env:  s.translationEnvMap(),
		LLM:  s.translateWithModel,
	}
}

func (s *Service) translateWithModel(ctx context.Context, providerID, modelID, systemPrompt, userPrompt string) (string, error) {
	runtime, err := s.openModels(ctx, s.DefaultCWD())
	if err != nil {
		return "", err
	}
	configured, ok := runtime.Provider(providerID)
	if !ok {
		return "", fmt.Errorf("未找到模型渠道: %s", providerID)
	}
	selected, ok := runtime.GetModel(providerID, modelID)
	if !ok {
		return "", fmt.Errorf("渠道 %s 中未找到模型: %s", providerID, modelID)
	}
	ref, err := selected.Ref()
	if err != nil {
		return "", err
	}
	config := cloneProductionConfig(s.production)
	config.AgentDir = s.paths.AgentDir
	config.WorkingDir = s.DefaultCWD()
	return app.TranslateWithProductionModel(ctx, config, configured, ref, systemPrompt, userPrompt)
}

func (s *Service) GetTranslationSettings() (translation.SettingsView, error) {
	if s == nil {
		return translation.SettingsView{}, errors.New("application service is unavailable")
	}
	s.translationMu.Lock()
	defer s.translationMu.Unlock()
	settings, err := translation.LoadSettings(s.paths.AgentDir)
	if err != nil {
		return translation.SettingsView{}, err
	}
	return translation.Project(settings), nil
}

func (s *Service) SaveTranslationSettings(update translation.SettingsUpdate) (translation.SettingsView, error) {
	if s == nil {
		return translation.SettingsView{}, errors.New("application service is unavailable")
	}
	s.translationMu.Lock()
	defer s.translationMu.Unlock()
	existing, err := translation.LoadSettings(s.paths.AgentDir)
	if err != nil {
		return translation.SettingsView{}, err
	}
	merged, err := translation.MergeUpdate(existing, update)
	if err != nil {
		return translation.SettingsView{}, err
	}
	if merged.Enabled {
		if err := translation.ValidateActive(merged); err != nil {
			return translation.SettingsView{}, err
		}
	}
	if err := translation.SaveSettings(s.paths.AgentDir, merged); err != nil {
		return translation.SettingsView{}, err
	}
	s.publishConfiguration("", true, false)
	return translation.Project(merged), nil
}

func (s *Service) TranslateThinking(ctx context.Context, req translation.TranslateRequest) (translation.TranslateResult, error) {
	if s == nil {
		return translation.TranslateResult{}, errors.New("application service is unavailable")
	}
	s.translationMu.Lock()
	settings, err := translation.LoadSettings(s.paths.AgentDir)
	s.translationMu.Unlock()
	if err != nil {
		return translation.TranslateResult{}, err
	}
	if !settings.Enabled {
		return translation.TranslateResult{}, errors.New("尚未启用思考翻译，请先在设置 → 翻译中开启")
	}
	runCtx, cancel := context.WithTimeout(normalizeContext(ctx), 65*time.Second)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	return s.newTranslator().Translate(runCtx, settings, s.translationCache, req, true)
}

func (s *Service) TestTranslation(ctx context.Context, update translation.SettingsUpdate, sample string) (translation.TestResult, error) {
	if s == nil {
		return translation.TestResult{}, errors.New("application service is unavailable")
	}
	s.translationMu.Lock()
	existing, err := translation.LoadSettings(s.paths.AgentDir)
	s.translationMu.Unlock()
	if err != nil {
		return translation.TestResult{}, err
	}
	merged, err := translation.MergeUpdate(existing, update)
	if err != nil {
		return translation.TestResult{}, err
	}
	if err := translation.ValidateActive(merged); err != nil {
		return translation.TestResult{}, err
	}
	sample = strings.TrimSpace(sample)
	if sample == "" {
		sample = translation.DefaultSampleText
	}
	runCtx, cancel := context.WithTimeout(normalizeContext(ctx), 35*time.Second)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	res, err := s.newTranslator().Translate(runCtx, merged, nil, translation.TranslateRequest{Text: sample}, false)
	if err != nil {
		return translation.TestResult{}, err
	}
	return translation.TestResult{
		Sample:    sample,
		Text:      res.Text,
		Mode:      res.Mode,
		Provider:  res.Provider,
		ModelID:   res.ModelID,
		LatencyMS: res.LatencyMS,
	}, nil
}
