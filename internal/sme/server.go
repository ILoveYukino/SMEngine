package sme

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	_ "github.com/jackc/pgx/v5/stdlib"
)

type Server struct {
	db       *sql.DB
	token    string
	mux      *http.ServeMux
	configMu sync.RWMutex
	settings modelSettings
}

type providerSettings struct {
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
	Model    string `json:"model"`
	APIKey   string `json:"api_key"`
}

type modelSettings struct {
	LLM       providerSettings `json:"llm"`
	Embedding providerSettings `json:"embedding"`
}

func OpenDB(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}
func Migrate(ctx context.Context, db *sql.DB, dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.sql"))
	if err != nil {
		return err
	}
	for _, f := range files {
		b, e := os.ReadFile(f)
		if e != nil {
			return e
		}
		if _, e = db.ExecContext(ctx, string(b)); e != nil {
			return fmt.Errorf("migration %s: %w", filepath.Base(f), e)
		}
	}
	return nil
}
func NewServer(db *sql.DB, token string) *Server {
	baseURL := strings.TrimRight(firstEnv("SME_LLM_BASE_URL", "LLM_BASE_URL", "DEEPSEEK_BASE_URL"), "/")
	if baseURL == "" {
		baseURL = "https://gcli.ggchan.dev/v1"
	}
	model := firstEnv("SME_LLM_MODEL", "LLM_MODEL", "DEEPSEEK_MODEL")
	if model == "" {
		model = "pg-gemini-3.5-flash-lite"
	}
	embeddingURL := strings.TrimRight(os.Getenv("SILICONFLOW_BASE_URL"), "/")
	if embeddingURL == "" {
		embeddingURL = "https://api.siliconflow.cn/v1"
	}
	embeddingModel := os.Getenv("SILICONFLOW_EMBEDDING_MODEL")
	if embeddingModel == "" {
		embeddingModel = "BAAI/bge-m3"
	}
	s := &Server{db: db, token: token, mux: http.NewServeMux(), settings: modelSettings{
		LLM:       providerSettings{Provider: providerFromURL(baseURL), BaseURL: baseURL, Model: model, APIKey: firstEnv("SME_LLM_API_KEY", "LLM_API_KEY", "DEEPSEEK_API_KEY")},
		Embedding: providerSettings{Provider: providerFromURL(embeddingURL), BaseURL: embeddingURL, Model: embeddingModel, APIKey: os.Getenv("SILICONFLOW_API_KEY")},
	}}
	var persisted []byte
	if err := db.QueryRow(`SELECT settings FROM app_settings WHERE id=1`).Scan(&persisted); err == nil {
		var stored modelSettings
		if json.Unmarshal(persisted, &stored) == nil {
			if stored.LLM.Provider != "" {
				s.settings.LLM = stored.LLM
			}
			if stored.Embedding.Provider != "" {
				s.settings.Embedding = stored.Embedding
			}
		}
	}
	log.Printf("event=model_config llm_base_url=%q llm_model=%q llm_key_configured=%t embedding_base_url=%q embedding_model=%q embedding_key_configured=%t", s.settings.LLM.BaseURL, s.settings.LLM.Model, strings.TrimSpace(s.settings.LLM.APIKey) != "", s.settings.Embedding.BaseURL, s.settings.Embedding.Model, strings.TrimSpace(s.settings.Embedding.APIKey) != "")
	s.routes()
	return s
}

func providerFromURL(base string) string {
	switch {
	case strings.Contains(base, "api.deepseek.com"):
		return "deepseek"
	case strings.Contains(base, "api.siliconflow.cn"):
		return "siliconflow"
	case strings.Contains(base, "gcli.ggchan.dev"):
		return "gcli"
	case strings.Contains(base, "api.openai.com"):
		return "openai"
	default:
		return "custom"
	}
}

func (s *Server) modelSettingsSnapshot() modelSettings {
	s.configMu.RLock()
	defer s.configMu.RUnlock()
	return s.settings
}

func firstEnv(keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	return ""
}
func (s *Server) Handler() http.Handler {
	return s.logRequests(s.recover(s.cors(s.auth(s.mux))))
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		log.Printf("event=http_request method=%q path=%q status=%d duration_ms=%d", r.Method, r.URL.Path, status, time.Since(started).Milliseconds())
	})
}
func (s *Server) routes() {
	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, map[string]any{"status": "ok", "service": "story-memory-engine", "version": "0.2.0"})
	})
	s.mux.HandleFunc("GET /api/workspaces", s.listWorkspaces)
	s.mux.HandleFunc("GET /api/settings", s.getSettings)
	s.mux.HandleFunc("PUT /api/settings", s.saveSettings)
	s.mux.HandleFunc("POST /api/settings/models", s.probeModels)
	s.mux.HandleFunc("POST /api/settings/test", s.testProvider)
	s.mux.HandleFunc("POST /api/workspaces", s.createWorkspace)
	s.mux.HandleFunc("DELETE /api/workspaces/{id}", s.deleteWorkspace)
	s.mux.HandleFunc("GET /api/workspaces/{id}/stories", s.listStories)
	s.mux.HandleFunc("POST /api/workspaces/{id}/stories", s.createStory)
	s.mux.HandleFunc("DELETE /api/stories/{id}", s.deleteStory)
	s.mux.HandleFunc("GET /api/stories/{id}/branches", s.listBranches)
	s.mux.HandleFunc("POST /api/stories/{id}/branches", s.createBranch)
	s.mux.HandleFunc("DELETE /api/branches/{id}", s.deleteBranch)
	s.mux.HandleFunc("GET /api/branches/{id}/threads", s.listThreads)
	s.mux.HandleFunc("POST /api/branches/{id}/threads", s.createThread)
	s.mux.HandleFunc("DELETE /api/threads/{id}", s.deleteThread)
	s.mux.HandleFunc("GET /api/threads/{id}/sessions", s.listSessions)
	s.mux.HandleFunc("POST /api/threads/{id}/sessions", s.createSession)
	s.mux.HandleFunc("GET /api/memories", s.searchMemories)
	s.mux.HandleFunc("POST /api/memories", s.captureMemory)
	s.mux.HandleFunc("GET /api/memories/{id}", s.getMemory)
	s.mux.HandleFunc("PATCH /api/memories/{id}", s.updateMemory)
	s.mux.HandleFunc("DELETE /api/memories/{id}", s.archiveMemory)
	s.mux.HandleFunc("POST /api/promotions", s.requestPromotion)
	s.mux.HandleFunc("GET /api/promotions", s.listPromotions)
	s.mux.HandleFunc("POST /api/promotions/{id}/review", s.reviewPromotion)
	s.mux.HandleFunc("POST /api/extractions", s.submitExtraction)
	s.mux.HandleFunc("GET /api/extractions/{id}", s.getExtraction)
	s.mux.HandleFunc("POST /api/extractions/{id}/retry", s.retryExtraction)
	s.mux.HandleFunc("POST /api/context", s.storyContext)
	s.mux.HandleFunc("POST /api/recall", s.storyRecallHandler)
	s.mux.HandleFunc("POST /api/snapshot", s.plotSnapshot)
	s.mux.HandleFunc("/mcp", s.mcp)
	s.mux.Handle("/", http.FileServer(http.Dir("web")))
}
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" && (strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/mcp") {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
				write(w, 401, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func safeSettings(settings modelSettings) map[string]any {
	return map[string]any{
		"llm":       map[string]any{"provider": settings.LLM.Provider, "base_url": settings.LLM.BaseURL, "model": settings.LLM.Model, "key_configured": strings.TrimSpace(settings.LLM.APIKey) != ""},
		"embedding": map[string]any{"provider": settings.Embedding.Provider, "base_url": settings.Embedding.BaseURL, "model": settings.Embedding.Model, "key_configured": strings.TrimSpace(settings.Embedding.APIKey) != ""},
	}
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	write(w, http.StatusOK, safeSettings(s.modelSettingsSnapshot()))
}

func validateProviderSettings(cfg providerSettings) error {
	parsed, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return errors.New("API Base URL 必须是有效的 http 或 https 地址")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return errors.New("请填写或探测选择一个模型")
	}
	return nil
}

func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request) {
	var request struct {
		LLM               providerSettings `json:"llm"`
		Embedding         providerSettings `json:"embedding"`
		ClearLLMKey       bool             `json:"clear_llm_key"`
		ClearEmbeddingKey bool             `json:"clear_embedding_key"`
	}
	if err := decode(r, &request); err != nil {
		write(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	incoming := modelSettings{LLM: request.LLM, Embedding: request.Embedding}
	current := s.modelSettingsSnapshot()
	if request.ClearLLMKey && strings.TrimSpace(incoming.LLM.APIKey) == "" {
		incoming.LLM.APIKey = ""
	} else if strings.TrimSpace(incoming.LLM.APIKey) == "" {
		incoming.LLM.APIKey = current.LLM.APIKey
	}
	if request.ClearEmbeddingKey && strings.TrimSpace(incoming.Embedding.APIKey) == "" {
		incoming.Embedding.APIKey = ""
	} else if strings.TrimSpace(incoming.Embedding.APIKey) == "" {
		incoming.Embedding.APIKey = current.Embedding.APIKey
	}
	incoming.LLM.BaseURL = strings.TrimRight(strings.TrimSpace(incoming.LLM.BaseURL), "/")
	incoming.Embedding.BaseURL = strings.TrimRight(strings.TrimSpace(incoming.Embedding.BaseURL), "/")
	incoming.LLM.Model = strings.TrimSpace(incoming.LLM.Model)
	incoming.Embedding.Model = strings.TrimSpace(incoming.Embedding.Model)
	if err := validateProviderSettings(incoming.LLM); err != nil {
		write(w, http.StatusBadRequest, map[string]string{"error": "LLM：" + err.Error()})
		return
	}
	if err := validateProviderSettings(incoming.Embedding); err != nil {
		write(w, http.StatusBadRequest, map[string]string{"error": "Embedding：" + err.Error()})
		return
	}
	if incoming.LLM.Provider == "" {
		incoming.LLM.Provider = providerFromURL(incoming.LLM.BaseURL)
	}
	if incoming.Embedding.Provider == "" {
		incoming.Embedding.Provider = providerFromURL(incoming.Embedding.BaseURL)
	}
	encoded, err := json.Marshal(incoming)
	if err != nil {
		write(w, http.StatusInternalServerError, map[string]string{"error": "无法编码模型配置"})
		return
	}
	if _, err = s.db.ExecContext(r.Context(), `INSERT INTO app_settings(id,settings,updated_at) VALUES(1,$1::jsonb,now()) ON CONFLICT(id) DO UPDATE SET settings=excluded.settings,updated_at=now()`, string(encoded)); err != nil {
		write(w, http.StatusInternalServerError, map[string]string{"error": "保存配置失败"})
		return
	}
	s.configMu.Lock()
	s.settings = incoming
	s.configMu.Unlock()
	log.Printf("event=model_config_saved llm_provider=%q llm_model=%q llm_key_configured=%t embedding_provider=%q embedding_model=%q embedding_key_configured=%t", incoming.LLM.Provider, incoming.LLM.Model, incoming.LLM.APIKey != "", incoming.Embedding.Provider, incoming.Embedding.Model, incoming.Embedding.APIKey != "")
	write(w, http.StatusOK, safeSettings(incoming))
}

type providerActionRequest struct {
	Service string           `json:"service"`
	Config  providerSettings `json:"config"`
}

func providerEndpoint(base, suffix string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(base, suffix) {
		return base
	}
	return base + suffix
}

func (s *Server) probeModels(w http.ResponseWriter, r *http.Request) {
	var in providerActionRequest
	if err := decode(r, &in); err != nil {
		write(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if in.Service != "llm" && in.Service != "embedding" {
		write(w, http.StatusBadRequest, map[string]string{"error": "service 必须是 llm 或 embedding"})
		return
	}
	if _, err := url.ParseRequestURI(in.Config.BaseURL); err != nil || strings.TrimSpace(in.Config.BaseURL) == "" {
		write(w, http.StatusBadRequest, map[string]string{"error": "请填写有效的 API Base URL"})
		return
	}
	if strings.TrimSpace(in.Config.APIKey) == "" {
		current := s.modelSettingsSnapshot()
		if in.Service == "llm" {
			in.Config.APIKey = current.LLM.APIKey
		} else {
			in.Config.APIKey = current.Embedding.APIKey
		}
	}
	if strings.TrimSpace(in.Config.APIKey) == "" {
		write(w, http.StatusBadRequest, map[string]string{"error": "请填写 API Key"})
		return
	}
	endpoint := providerEndpoint(in.Config.BaseURL, "/models")
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		write(w, http.StatusBadRequest, map[string]string{"error": "无法创建模型列表请求"})
		return
	}
	req.Header.Set("Authorization", "Bearer "+in.Config.APIKey)
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		write(w, http.StatusBadGateway, map[string]string{"error": "连接供应商失败：" + err.Error()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		write(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("供应商返回 HTTP %d，检查 Base URL 和 API Key", resp.StatusCode)})
		return
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&payload); err != nil {
		write(w, http.StatusBadGateway, map[string]string{"error": "模型列表响应无法解析"})
		return
	}
	models := make([]string, 0, len(payload.Data))
	for _, item := range payload.Data {
		if item.ID != "" {
			models = append(models, item.ID)
		}
	}
	sort.Strings(models)
	log.Printf("event=model_probe service=%q models=%d", in.Service, len(models))
	write(w, http.StatusOK, map[string]any{"models": models})
}

func (s *Server) testProvider(w http.ResponseWriter, r *http.Request) {
	var in providerActionRequest
	if err := decode(r, &in); err != nil {
		write(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := validateProviderSettings(in.Config); err != nil {
		write(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if strings.TrimSpace(in.Config.APIKey) == "" {
		current := s.modelSettingsSnapshot()
		if in.Service == "llm" {
			in.Config.APIKey = current.LLM.APIKey
		} else if in.Service == "embedding" {
			in.Config.APIKey = current.Embedding.APIKey
		} else {
			write(w, http.StatusBadRequest, map[string]string{"error": "service 必须是 llm 或 embedding"})
			return
		}
	}
	if strings.TrimSpace(in.Config.APIKey) == "" {
		write(w, http.StatusBadRequest, map[string]string{"error": "请填写 API Key"})
		return
	}
	var endpoint string
	var body any
	if in.Service == "llm" {
		endpoint = providerEndpoint(in.Config.BaseURL, "/chat/completions")
		body = map[string]any{"model": in.Config.Model, "messages": []map[string]string{{"role": "user", "content": "Reply with OK."}}, "max_tokens": 8, "temperature": 0}
	} else if in.Service == "embedding" {
		endpoint = providerEndpoint(in.Config.BaseURL, "/embeddings")
		body = map[string]any{"model": in.Config.Model, "input": []string{"Story Memory Engine connection test"}, "encoding_format": "float"}
	} else {
		write(w, http.StatusBadRequest, map[string]string{"error": "service 必须是 llm 或 embedding"})
		return
	}
	encoded, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		write(w, http.StatusBadRequest, map[string]string{"error": "无法创建连通性测试请求"})
		return
	}
	req.Header.Set("Authorization", "Bearer "+in.Config.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 35 * time.Second}).Do(req)
	if err != nil {
		write(w, http.StatusBadGateway, map[string]string{"error": "连接供应商失败：" + err.Error()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		write(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("供应商返回 HTTP %d，请检查模型和 API Key", resp.StatusCode)})
		return
	}
	if in.Service == "embedding" {
		var payload struct {
			Data []struct {
				Vector []float64 `json:"embedding"`
			} `json:"data"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil || len(payload.Data) == 0 {
			write(w, http.StatusBadGateway, map[string]string{"error": "Embedding 响应格式无效"})
			return
		}
		dimensions := len(payload.Data[0].Vector)
		if dimensions != 1024 {
			write(w, http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("模型返回 %d 维向量，当前数据库要求 1024 维", dimensions), "dimensions": dimensions})
			return
		}
		write(w, http.StatusOK, map[string]any{"ok": true, "message": fmt.Sprintf("连接成功，向量维度 %d", dimensions), "dimensions": dimensions})
		return
	}
	write(w, http.StatusOK, map[string]any{"ok": true, "message": "LLM 连接成功"})
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Session-Id")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		next.ServeHTTP(w, r)
	})
}
func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				write(w, 500, map[string]string{"error": fmt.Sprint(v)})
			}
		}()
		next.ServeHTTP(w, r)
	})
}
func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, err error) {
	status := 400
	if errors.Is(err, sql.ErrNoRows) {
		status = 404
	}
	write(w, status, map[string]string{"error": err.Error()})
}
func decode(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}
func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	rows, e := s.db.QueryContext(r.Context(), `select id,name,created_at from workspaces order by created_at`)
	if e != nil {
		fail(w, e)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, name string
		var at time.Time
		if e = rows.Scan(&id, &name, &at); e != nil {
			fail(w, e)
			return
		}
		out = append(out, map[string]any{"id": id, "name": name, "created_at": at})
	}
	write(w, 200, out)
}
func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if e := decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		fail(w, errors.New("name is required"))
		return
	}
	var id string
	e := s.db.QueryRowContext(r.Context(), `insert into workspaces(name) values($1) returning id`, in.Name).Scan(&id)
	if e != nil {
		fail(w, e)
		return
	}
	write(w, 201, map[string]string{"id": id, "name": in.Name})
}
func (s *Server) listStories(w http.ResponseWriter, r *http.Request) {
	s.listChildren(w, r, "select id,name,description,created_at from stories where workspace_id=$1 order by created_at", r.PathValue("id"))
}
func (s *Server) listBranches(w http.ResponseWriter, r *http.Request) {
	s.listChildren(w, r, "select id,name,description,created_at from branches where story_id=$1 order by created_at", r.PathValue("id"))
}
func (s *Server) listThreads(w http.ResponseWriter, r *http.Request) {
	s.listChildren(w, r, "select id,name,description,created_at from threads where branch_id=$1 order by created_at", r.PathValue("id"))
}
func (s *Server) listChildren(w http.ResponseWriter, r *http.Request, q, id string) {
	rows, e := s.db.QueryContext(r.Context(), q, id)
	if e != nil {
		fail(w, e)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var a, b, c string
		var at time.Time
		if e = rows.Scan(&a, &b, &c, &at); e != nil {
			fail(w, e)
			return
		}
		out = append(out, map[string]any{"id": a, "name": b, "description": c, "created_at": at})
	}
	write(w, 200, out)
}
func (s *Server) createStory(w http.ResponseWriter, r *http.Request) {
	var in named
	if e := decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	var id string
	e := s.db.QueryRowContext(r.Context(), `insert into stories(workspace_id,name,description) values($1,$2,$3) returning id`, r.PathValue("id"), in.Name, in.Description).Scan(&id)
	if e != nil {
		fail(w, e)
		return
	}
	write(w, 201, map[string]any{"id": id, "name": in.Name})
}
func (s *Server) createBranch(w http.ResponseWriter, r *http.Request) {
	var in named
	if e := decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	var id string
	e := s.db.QueryRowContext(r.Context(), `insert into branches(story_id,name,description) values($1,$2,$3) returning id`, r.PathValue("id"), in.Name, in.Description).Scan(&id)
	if e != nil {
		fail(w, e)
		return
	}
	write(w, 201, map[string]any{"id": id, "name": in.Name})
}
func (s *Server) createThread(w http.ResponseWriter, r *http.Request) {
	var in named
	if e := decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	var id string
	e := s.db.QueryRowContext(r.Context(), `insert into threads(branch_id,name,description) values($1,$2,$3) returning id`, r.PathValue("id"), in.Name, in.Description).Scan(&id)
	if e != nil {
		fail(w, e)
		return
	}
	write(w, 201, map[string]any{"id": id, "name": in.Name})
}

type named struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	rows, e := s.db.QueryContext(r.Context(), `select id,name,started_at,ended_at from sessions where thread_id=$1 order by started_at desc`, r.PathValue("id"))
	if e != nil {
		fail(w, e)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, name string
		var started time.Time
		var ended sql.NullTime
		if e = rows.Scan(&id, &name, &started, &ended); e != nil {
			fail(w, e)
			return
		}
		var endedAt any
		if ended.Valid {
			endedAt = ended.Time
		}
		out = append(out, map[string]any{"id": id, "name": name, "started_at": started, "ended_at": endedAt})
	}
	write(w, 200, out)
}
func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	var in named
	if r.Body != nil && r.ContentLength != 0 {
		if e := decode(r, &in); e != nil {
			fail(w, e)
			return
		}
	}
	var id string
	e := s.db.QueryRowContext(r.Context(), `insert into sessions(thread_id,name) values($1,$2) returning id`, r.PathValue("id"), in.Name).Scan(&id)
	if e != nil {
		fail(w, e)
		return
	}
	write(w, 201, map[string]any{"id": id, "name": in.Name})
}

type scope struct{ Workspace, Story, Branch, Thread, Session string }

func (s *Server) resolve(ctx context.Context, sessionID string) (scope, error) {
	var x scope
	x.Session = sessionID
	e := s.db.QueryRowContext(ctx, `select w.id,st.id,b.id,t.id from sessions se join threads t on t.id=se.thread_id join branches b on b.id=t.branch_id join stories st on st.id=b.story_id join workspaces w on w.id=st.workspace_id where se.id=$1`, sessionID).Scan(&x.Workspace, &x.Story, &x.Branch, &x.Thread)
	return x, e
}

type memoryInput struct {
	SessionID  string         `json:"session_id"`
	Kind       string         `json:"kind"`
	Title      string         `json:"title"`
	Content    string         `json:"content"`
	Data       map[string]any `json:"data"`
	ScopeType  string         `json:"scope_type"`
	Confidence string         `json:"confidence"`
	SourceText string         `json:"source_text"`
	Status     string         `json:"status"`
}
type memory struct {
	ID              string         `json:"id"`
	ScopeType       string         `json:"scope_type"`
	Kind            string         `json:"kind"`
	Title           string         `json:"title"`
	Content         string         `json:"content"`
	Data            map[string]any `json:"data"`
	Status          string         `json:"status"`
	Confidence      string         `json:"confidence"`
	SourceSessionID *string        `json:"source_session_id,omitempty"`
	Embedded        bool           `json:"embedded"`
	CreatedAt       time.Time      `json:"created_at"`
	UpdatedAt       time.Time      `json:"updated_at"`
}

func (s *Server) captureMemory(w http.ResponseWriter, r *http.Request) {
	var in memoryInput
	if e := decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	x, e := s.resolve(r.Context(), in.SessionID)
	if e != nil {
		fail(w, e)
		return
	}
	if in.Kind == "" {
		in.Kind = "note"
	}
	if in.Confidence == "" {
		in.Confidence = "confirmed"
	}
	if in.ScopeType == "" {
		in.ScopeType = "THREAD"
	}
	if in.Data == nil {
		in.Data = map[string]any{}
	}
	if !validKind(in.Kind) {
		fail(w, errors.New("invalid memory kind"))
		return
	}
	col, val := scopeColumn(in.ScopeType, x)
	if col == "" {
		fail(w, errors.New("scope must be current THREAD, BRANCH, STORY, or WORKSPACE"))
		return
	}
	raw, _ := json.Marshal(in.Data)
	var embedding string
	if vectors, err := s.embedTexts(r.Context(), []string{in.Title + "\n" + in.Content}); err == nil && len(vectors) == 1 {
		embedding = vectorLiteral(vectors[0])
	}
	var m memory
	var source any = in.SessionID
	e = s.db.QueryRowContext(r.Context(), `insert into memory_items(scope_type,`+col+`,kind,title,content,data,confidence,source_session_id,source_text,embedding) values($1,$2,$3,$4,$5,$6,$7,$8,$9,NULLIF($10::text,'')::vector) returning id,scope_type,kind,title,content,data,status,confidence,source_session_id,embedding IS NOT NULL,created_at,updated_at`, in.ScopeType, val, in.Kind, in.Title, in.Content, raw, in.Confidence, source, in.SourceText, embedding).Scan(&m.ID, &m.ScopeType, &m.Kind, &m.Title, &m.Content, &raw, &m.Status, &m.Confidence, &m.SourceSessionID, &m.Embedded, &m.CreatedAt, &m.UpdatedAt)
	if e != nil {
		fail(w, e)
		return
	}
	_ = json.Unmarshal(raw, &m.Data)
	write(w, 201, m)
}
func validKind(k string) bool {
	switch k {
	case "world", "character", "state", "relationship", "event", "plot", "rule", "note", "checkpoint":
		return true
	}
	return false
}
func scopeColumn(t string, x scope) (string, string) {
	switch t {
	case "THREAD":
		return "thread_id", x.Thread
	case "BRANCH":
		return "branch_id", x.Branch
	case "STORY":
		return "story_id", x.Story
	case "WORKSPACE":
		return "workspace_id", x.Workspace
	}
	return "", ""
}
func (s *Server) searchMemories(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("session_id")
	x, e := s.resolve(r.Context(), sessionID)
	if e != nil {
		fail(w, e)
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	kind := r.URL.Query().Get("kind")
	var queryEmbedding string
	if q != "" {
		if vectors, err := s.embedTexts(r.Context(), []string{q}); err == nil && len(vectors) == 1 {
			queryEmbedding = vectorLiteral(vectors[0])
		}
	}
	rows, e := s.db.QueryContext(r.Context(), `select id,scope_type,kind,title,content,data,status,confidence,source_session_id,embedding IS NOT NULL,created_at,updated_at from memory_items where status in ('active','candidate') and (workspace_id=$1 or story_id=$2 or branch_id=$3 or thread_id=$4) and ($5='' or kind=$5) and ($6='' or to_tsvector('simple',coalesce(title,'')||' '||content) @@ plainto_tsquery('simple',$6) or ($7<>'' and embedding is not null)) order by case when $6='' then 0 else (case when to_tsvector('simple',coalesce(title,'')||' '||content) @@ plainto_tsquery('simple',$6) then ts_rank(to_tsvector('simple',coalesce(title,'')||' '||content),plainto_tsquery('simple',$6)) else 0 end) + (case when $7<>'' and embedding is not null then 1-(embedding <=> $7::vector) else 0 end) end desc,case scope_type when 'THREAD' then 1 when 'BRANCH' then 2 when 'STORY' then 3 else 4 end,updated_at desc limit 200`, x.Workspace, x.Story, x.Branch, x.Thread, kind, q, queryEmbedding)
	if e != nil {
		fail(w, e)
		return
	}
	defer rows.Close()
	out := []memory{}
	for rows.Next() {
		var m memory
		var raw []byte
		if e = rows.Scan(&m.ID, &m.ScopeType, &m.Kind, &m.Title, &m.Content, &raw, &m.Status, &m.Confidence, &m.SourceSessionID, &m.Embedded, &m.CreatedAt, &m.UpdatedAt); e != nil {
			fail(w, e)
			return
		}
		_ = json.Unmarshal(raw, &m.Data)
		out = append(out, m)
	}
	write(w, 200, out)
}
func (s *Server) getMemory(w http.ResponseWriter, r *http.Request) {
	m, e := s.oneMemory(r.Context(), r.PathValue("id"))
	if e != nil {
		fail(w, e)
		return
	}
	write(w, 200, m)
}
func (s *Server) oneMemory(ctx context.Context, id string) (memory, error) {
	var m memory
	var raw []byte
	e := s.db.QueryRowContext(ctx, `select id,scope_type,kind,title,content,data,status,confidence,source_session_id,embedding IS NOT NULL,created_at,updated_at from memory_items where id=$1`, id).Scan(&m.ID, &m.ScopeType, &m.Kind, &m.Title, &m.Content, &raw, &m.Status, &m.Confidence, &m.SourceSessionID, &m.Embedded, &m.CreatedAt, &m.UpdatedAt)
	_ = json.Unmarshal(raw, &m.Data)
	return m, e
}
func (s *Server) updateMemory(w http.ResponseWriter, r *http.Request) {
	old, e := s.oneMemory(r.Context(), r.PathValue("id"))
	if e != nil {
		fail(w, e)
		return
	}
	var in struct {
		Title      *string        `json:"title"`
		Content    *string        `json:"content"`
		Data       map[string]any `json:"data"`
		Status     *string        `json:"status"`
		ChangeNote string         `json:"change_note"`
	}
	if e = decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	if in.Title != nil {
		old.Title = *in.Title
	}
	if in.Content != nil {
		old.Content = *in.Content
	}
	if in.Data != nil {
		old.Data = in.Data
	}
	if in.Status != nil {
		old.Status = *in.Status
	}
	embeddingChanged := in.Title != nil || in.Content != nil
	var embedding string
	if embeddingChanged {
		if vectors, err := s.embedTexts(r.Context(), []string{old.Title + "\n" + old.Content}); err == nil && len(vectors) == 1 {
			embedding = vectorLiteral(vectors[0])
		}
	}
	raw, _ := json.Marshal(old.Data)
	tx, e := s.db.BeginTx(r.Context(), nil)
	if e != nil {
		fail(w, e)
		return
	}
	defer tx.Rollback()
	_, e = tx.ExecContext(r.Context(), `insert into memory_versions(memory_id,scope_type,content,data,status,change_note) values($1,$2,$3,$4,$5,$6)`, old.ID, old.ScopeType, old.Content, raw, old.Status, in.ChangeNote)
	if e != nil {
		fail(w, e)
		return
	}
	_, e = tx.ExecContext(r.Context(), `update memory_items set title=$2,content=$3,data=$4,status=$5,embedding=case when $6 then NULLIF($7::text,'')::vector else embedding end where id=$1`, old.ID, old.Title, old.Content, raw, old.Status, embeddingChanged, embedding)
	if e != nil {
		fail(w, e)
		return
	}
	if e = tx.Commit(); e != nil {
		fail(w, e)
		return
	}
	m, _ := s.oneMemory(r.Context(), old.ID)
	write(w, 200, m)
}
func (s *Server) archiveMemory(w http.ResponseWriter, r *http.Request) {
	_, e := s.db.ExecContext(r.Context(), `update memory_items set status='archived' where id=$1`, r.PathValue("id"))
	if e != nil {
		fail(w, e)
		return
	}
	write(w, 200, map[string]string{"status": "archived"})
}

func (s *Server) deleteWorkspace(w http.ResponseWriter, r *http.Request) {
	s.deleteStoryEntity(w, r, "workspaces")
}

func (s *Server) deleteStory(w http.ResponseWriter, r *http.Request) {
	s.deleteStoryEntity(w, r, "stories")
}

func (s *Server) deleteBranch(w http.ResponseWriter, r *http.Request) {
	s.deleteStoryEntity(w, r, "branches")
}

func (s *Server) deleteThread(w http.ResponseWriter, r *http.Request) {
	s.deleteStoryEntity(w, r, "threads")
}

func (s *Server) deleteStoryEntity(w http.ResponseWriter, r *http.Request, table string) {
	result, err := s.db.ExecContext(r.Context(), `delete from `+table+` where id=$1`, r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		fail(w, err)
		return
	}
	if deleted == 0 {
		fail(w, sql.ErrNoRows)
		return
	}
	write(w, 200, map[string]any{"deleted": true})
}

func (s *Server) storyContext(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SessionID string `json:"session_id"`
		Query     string `json:"query"`
		Limit     int    `json:"limit"`
	}
	if e := decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	x, e := s.resolve(r.Context(), in.SessionID)
	if e != nil {
		fail(w, e)
		return
	}
	if in.Limit < 1 || in.Limit > 100 {
		in.Limit = 30
	}
	rows, e := s.db.QueryContext(r.Context(), `select id,scope_type,kind,title,content,data,status,confidence,source_session_id,embedding IS NOT NULL,created_at,updated_at from memory_items where status='active' and (workspace_id=$1 or story_id=$2 or branch_id=$3 or thread_id=$4) order by case scope_type when 'THREAD' then 1 when 'BRANCH' then 2 when 'STORY' then 3 else 4 end,case kind when 'checkpoint' then 1 when 'state' then 2 when 'character' then 3 else 4 end,updated_at desc limit $5`, x.Workspace, x.Story, x.Branch, x.Thread, in.Limit)
	if e != nil {
		fail(w, e)
		return
	}
	defer rows.Close()
	ms := []memory{}
	for rows.Next() {
		var m memory
		var raw []byte
		if e = rows.Scan(&m.ID, &m.ScopeType, &m.Kind, &m.Title, &m.Content, &raw, &m.Status, &m.Confidence, &m.SourceSessionID, &m.Embedded, &m.CreatedAt, &m.UpdatedAt); e != nil {
			fail(w, e)
			return
		}
		_ = json.Unmarshal(raw, &m.Data)
		ms = append(ms, m)
	}
	write(w, 200, map[string]any{"thread_id": x.Thread, "branch_id": x.Branch, "story_id": x.Story, "workspace_id": x.Workspace, "memories": ms})
}

type storyRecallInput struct {
	SessionID         string `json:"session_id"`
	Prompt            string `json:"prompt"`
	RecentTurns       string `json:"recent_turns"`
	POVCharacter      string `json:"pov_character"`
	Audience          string `json:"audience"`
	MaxContextTokens  int    `json:"max_context_tokens"`
	IncludeCandidates bool   `json:"include_candidates"`
}

type recallRankedMemory struct {
	Memory    memory   `json:"memory"`
	Score     float64  `json:"score"`
	Reasons   []string `json:"reasons"`
	StoryView string   `json:"story_view"`
}

func (s *Server) storyRecallHandler(w http.ResponseWriter, r *http.Request) {
	var in storyRecallInput
	if err := decode(r, &in); err != nil {
		fail(w, err)
		return
	}
	out, err := s.buildStoryRecall(r.Context(), in)
	if err != nil {
		fail(w, err)
		return
	}
	write(w, http.StatusOK, out)
}

func (s *Server) mcpStoryRecall(ctx context.Context, args map[string]any) (map[string]any, error) {
	in := storyRecallInput{
		SessionID: str(args["session_id"]), Prompt: str(args["prompt"]), RecentTurns: str(args["recent_turns"]),
		POVCharacter: str(args["pov_character"]), Audience: str(args["audience"]),
	}
	if n, ok := args["max_context_tokens"].(float64); ok {
		in.MaxContextTokens = int(n)
	}
	if b, ok := args["include_candidates"].(bool); ok {
		in.IncludeCandidates = b
	}
	return s.buildStoryRecall(ctx, in)
}

func (s *Server) buildStoryRecall(ctx context.Context, in storyRecallInput) (map[string]any, error) {
	started := time.Now()
	in.SessionID = strings.TrimSpace(in.SessionID)
	in.Prompt = strings.TrimSpace(in.Prompt)
	in.RecentTurns = strings.TrimSpace(in.RecentTurns)
	in.POVCharacter = strings.TrimSpace(in.POVCharacter)
	in.Audience = strings.ToLower(strings.TrimSpace(in.Audience))
	if in.SessionID == "" || in.Prompt == "" {
		return nil, errors.New("session_id and prompt are required")
	}
	if in.Audience == "" {
		in.Audience = "author"
	}
	if in.Audience != "author" && in.Audience != "reader" {
		return nil, errors.New("audience must be author or reader")
	}
	if in.MaxContextTokens == 0 {
		in.MaxContextTokens = 3000
	}
	if in.MaxContextTokens < 500 {
		in.MaxContextTokens = 500
	}
	if in.MaxContextTokens > 8000 {
		in.MaxContextTokens = 8000
	}
	scope, err := s.resolve(ctx, in.SessionID)
	if err != nil {
		return nil, err
	}
	query := in.Prompt
	if in.RecentTurns != "" {
		query += "\n最近对话摘要：\n" + in.RecentTurns
	}
	var vector string
	vectorOK := false
	if vectors, embedErr := s.embedTexts(ctx, []string{query}); embedErr == nil && len(vectors) == 1 {
		vector, vectorOK = vectorLiteral(vectors[0]), true
	}
	rows, err := s.db.QueryContext(ctx, `
		select id,scope_type,kind,title,content,data,status,confidence,source_session_id,embedding IS NOT NULL,created_at,updated_at,
		       coalesce(ts_rank(to_tsvector('simple',coalesce(title,'')||' '||content),plainto_tsquery('simple',$5)),0)::float8,
		       case when $6<>'' and embedding is not null then greatest(0,1-(embedding <=> $6::vector)) else 0 end::float8
		from memory_items
		where (status='active' or (status='candidate' and $7))
		  and (workspace_id=$1 or story_id=$2 or branch_id=$3 or thread_id=$4)
		order by (case when $6<>'' and embedding is not null then 0.65*greatest(0,1-(embedding <=> $6::vector)) else 0 end
		          + 0.35*coalesce(ts_rank(to_tsvector('simple',coalesce(title,'')||' '||content),plainto_tsquery('simple',$5)),0)/(coalesce(ts_rank(to_tsvector('simple',coalesce(title,'')||' '||content),plainto_tsquery('simple',$5)),0)+0.05)) desc,
		         updated_at desc limit 800`, scope.Workspace, scope.Story, scope.Branch, scope.Thread, query, vector, in.IncludeCandidates)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := make([]recallRankedMemory, 0, 128)
	for rows.Next() {
		var m memory
		var raw []byte
		var lexical, semantic float64
		if err := rows.Scan(&m.ID, &m.ScopeType, &m.Kind, &m.Title, &m.Content, &raw, &m.Status, &m.Confidence, &m.SourceSessionID, &m.Embedded, &m.CreatedAt, &m.UpdatedAt, &lexical, &semantic); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &m.Data); err != nil || m.Data == nil {
			m.Data = map[string]any{}
		}
		view := recallStoryView(m)
		if view == "secret" && !recallSecretVisible(m, in.Audience, in.POVCharacter) {
			continue
		}
		if m.Status == "candidate" && !in.IncludeCandidates {
			continue
		}
		lexicalScore := lexical / (lexical + 0.05)
		if lexicalScore < 0 {
			lexicalScore = 0
		}
		if lexicalScore > 1 {
			lexicalScore = 1
		}
		if semantic > 1 {
			semantic = 1
		}
		if semantic < 0 {
			semantic = 0
		}
		score := 0.65*semantic + 0.35*lexicalScore
		reasons := []string{}
		if semantic > 0.05 {
			reasons = append(reasons, "语义相似")
		}
		if lexical > 0 {
			reasons = append(reasons, "关键词匹配")
		}
		all = append(all, recallRankedMemory{Memory: m, Score: score, Reasons: reasons, StoryView: view})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(all) == 0 {
		log.Printf("event=story_recall session_id=%q query_chars=%d candidates=0 packed=0 embedding_ok=%t duration_ms=%d", in.SessionID, utf8.RuneCountInString(query), vectorOK, time.Since(started).Milliseconds())
		return map[string]any{"thread_id": scope.Thread, "context_text": "当前可见范围内没有召回到已确认的相关记忆。请以用户当前提供的信息为准，不要补造故事事实。", "items": []any{}, "counts": map[string]int{"network": 0, "state": 0, "plot": 0, "foreshadow": 0, "secret": 0, "other": 0}, "warnings": []string{}}, nil
	}
	knownNames := make(map[string]struct{})
	for _, item := range all {
		if item.Memory.Kind == "relationship" {
			from, to := recallRelationEndpoints(item.Memory)
			if from != "" {
				knownNames[from] = struct{}{}
			}
			if to != "" {
				knownNames[to] = struct{}{}
			}
		}
	}
	for _, item := range all {
		if item.Memory.Kind == "character" {
			if name := recallCharacterName(item.Memory); name != "" {
				knownNames[name] = struct{}{}
			}
		}
	}
	names := make([]string, 0, len(knownNames))
	for name := range knownNames {
		if len([]rune(name)) >= 2 {
			names = append(names, name)
		}
	}
	mentioned := make(map[string]struct{})
	for _, name := range names {
		if strings.Contains(query, name) {
			mentioned[name] = struct{}{}
		}
	}
	for i := range all {
		for name := range mentioned {
			if recallMemoryMentions(all[i].Memory, name) {
				all[i].Score += 0.22
				all[i].Reasons = appendUnique(all[i].Reasons, "人物命中")
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Score > all[j].Score })
	seedEntities := make(map[string]struct{}, len(mentioned))
	for name := range mentioned {
		seedEntities[name] = struct{}{}
	}
	seedCount := min(12, len(all))
	for i := 0; i < seedCount; i++ {
		if all[i].Score < 0.08 {
			continue
		}
		for name := range knownNames {
			if len([]rune(name)) >= 2 && recallMemoryMentions(all[i].Memory, name) {
				seedEntities[name] = struct{}{}
			}
		}
	}
	for i := range all {
		matched := 0
		for name := range seedEntities {
			if recallMemoryMentions(all[i].Memory, name) {
				matched++
			}
		}
		if matched > 0 && all[i].Score < 0.55 {
			boost := math.Min(0.12*float64(matched), 0.24)
			all[i].Score += boost
			all[i].Reasons = appendUnique(all[i].Reasons, "人物/关系网络扩展")
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Score > all[j].Score })
	maxItems := 32
	selected := make([]recallRankedMemory, 0, maxItems)
	counts := map[string]int{}
	usedTokens := 0
	for _, item := range all {
		if item.Score < 0.03 || len(selected) >= maxItems {
			continue
		}
		line := fmt.Sprintf("- %s：%s [memory_id=%s; scope=%s; status=%s; confidence=%s]", recallTitle(item.Memory), strings.TrimSpace(item.Memory.Content), item.Memory.ID, item.Memory.ScopeType, item.Memory.Status, item.Memory.Confidence)
		cost := recallTokenEstimate(line)
		if usedTokens+cost > in.MaxContextTokens {
			continue
		}
		usedTokens += cost
		selected = append(selected, item)
		counts[item.StoryView]++
	}
	sections := []struct{ view, title string }{{"network", "人物与关系"}, {"state", "当前状态与设定"}, {"plot", "相关剧情"}, {"foreshadow", "待回收伏笔"}, {"secret", "作者侧秘密"}, {"other", "其他相关记忆"}}
	var context strings.Builder
	context.WriteString("故事记忆上下文（仅限当前线程及祖先共享范围）：\n请以有来源的已记录事实为准；区分确认事实与推断；伏笔未回收前不要写成已经发生的结果。")
	if in.POVCharacter != "" {
		context.WriteString(" 当前视角人物：" + in.POVCharacter + "。不要让该人物得知其不知道的秘密。")
	}
	for _, section := range sections {
		items := make([]recallRankedMemory, 0)
		for _, item := range selected {
			if item.StoryView == section.view {
				items = append(items, item)
			}
		}
		if len(items) == 0 {
			continue
		}
		context.WriteString("\n\n## " + section.title)
		for _, item := range items {
			context.WriteString("\n- " + recallTitle(item.Memory) + "：" + strings.TrimSpace(item.Memory.Content))
			context.WriteString(fmt.Sprintf(" [memory_id=%s; scope=%s; status=%s; confidence=%s]", item.Memory.ID, item.Memory.ScopeType, item.Memory.Status, item.Memory.Confidence))
		}
	}
	warnings := []string{}
	if in.IncludeCandidates {
		warnings = append(warnings, "上下文包含待审核候选，请谨慎区分 candidate 与正式记忆。")
	}
	if !vectorOK {
		warnings = append(warnings, "向量服务不可用，本次使用全文和人物网络匹配。")
	}
	log.Printf("event=story_recall session_id=%q query_chars=%d candidates=%d packed=%d token_estimate=%d embedding_ok=%t pov_set=%t audience=%q duration_ms=%d", in.SessionID, utf8.RuneCountInString(query), len(all), len(selected), usedTokens, vectorOK, in.POVCharacter != "", in.Audience, time.Since(started).Milliseconds())
	for _, section := range []string{"network", "state", "plot", "foreshadow", "secret", "other"} {
		if _, ok := counts[section]; !ok {
			counts[section] = 0
		}
	}
	if in.Audience == "reader" {
		warnings = append(warnings, "reader 视角已排除秘密记忆。")
	}
	if in.POVCharacter != "" {
		warnings = append(warnings, "已按视角人物的知情名单过滤秘密。")
	}
	outItems := make([]map[string]any, 0, len(selected))
	for _, item := range selected {
		m := item.Memory
		outItems = append(outItems, map[string]any{"id": m.ID, "scope_type": m.ScopeType, "kind": m.Kind, "title": m.Title, "content": m.Content, "data": m.Data, "status": m.Status, "confidence": m.Confidence, "source_session_id": m.SourceSessionID, "updated_at": m.UpdatedAt, "score": item.Score, "reasons": item.Reasons, "story_view": item.StoryView})
	}
	return map[string]any{"thread_id": scope.Thread, "story_id": scope.Story, "audience": in.Audience, "pov_character": in.POVCharacter, "context_text": context.String(), "items": outItems, "counts": counts, "token_estimate": usedTokens, "warnings": warnings}, nil
}

func recallStoryView(m memory) string {
	if view, ok := m.Data["story_view"].(string); ok && view != "" {
		return view
	}
	if value, ok := m.Data["secret"].(bool); ok && value {
		return "secret"
	}
	if value, ok := m.Data["foreshadow"].(bool); ok && value {
		return "foreshadow"
	}
	switch m.Kind {
	case "character", "relationship":
		return "network"
	case "event", "plot":
		return "plot"
	case "world", "state", "rule", "checkpoint":
		return "state"
	default:
		return "other"
	}
}

func recallSecretVisible(m memory, audience, pov string) bool {
	if audience == "reader" {
		return false
	}
	if pov == "" {
		return true
	}
	values, _ := m.Data["knows"].([]any)
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(str(value)), pov) {
			return true
		}
	}
	return false
}

func recallMemoryMentions(m memory, name string) bool {
	if name == "" {
		return false
	}
	if m.Kind == "character" && strings.EqualFold(recallCharacterName(m), name) {
		return true
	}
	from, to := recallRelationEndpoints(m)
	if strings.EqualFold(from, name) || strings.EqualFold(to, name) {
		return true
	}
	if aliases, ok := m.Data["aliases"].([]any); ok {
		for _, alias := range aliases {
			if strings.EqualFold(strings.TrimSpace(str(alias)), name) {
				return true
			}
		}
	}
	return strings.Contains(m.Title+" "+m.Content, name)
}

func recallCharacterName(m memory) string {
	if name := strings.TrimSpace(str(m.Data["name"])); name != "" {
		return name
	}
	return strings.TrimSpace(m.Title)
}

func recallRelationEndpoints(m memory) (string, string) {
	from := firstNonempty(str(m.Data["from"]), str(m.Data["source_character"]), str(m.Data["source"]), str(m.Data["subject"]), str(m.Data["from_character"]))
	to := firstNonempty(str(m.Data["to"]), str(m.Data["target_character"]), str(m.Data["target"]), str(m.Data["object"]), str(m.Data["to_character"]))
	return strings.TrimSpace(from), strings.TrimSpace(to)
}

func recallTitle(m memory) string {
	if strings.TrimSpace(m.Title) != "" {
		return strings.TrimSpace(m.Title)
	}
	return m.Kind
}

func recallTokenEstimate(text string) int {
	runes := utf8.RuneCountInString(text)
	if runes < 1 {
		return 1
	}
	return (runes + 1) / 2
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func firstNonempty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (s *Server) requestPromotion(w http.ResponseWriter, r *http.Request) {
	var in struct {
		MemoryID    string `json:"memory_id"`
		TargetScope string `json:"target_scope_type"`
		TargetID    string `json:"target_id"`
		Reason      string `json:"reason"`
	}
	if e := decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	m, e := s.oneMemory(r.Context(), in.MemoryID)
	if e != nil {
		fail(w, e)
		return
	}
	if m.ScopeType != "THREAD" {
		fail(w, errors.New("only thread-private memories can be promoted"))
		return
	}
	var ok bool
	switch in.TargetScope {
	case "BRANCH":
		e = s.db.QueryRowContext(r.Context(), `select exists(select 1 from threads t where t.id=(select thread_id from memory_items where id=$1) and t.branch_id=$2)`, in.MemoryID, in.TargetID).Scan(&ok)
	case "STORY":
		e = s.db.QueryRowContext(r.Context(), `select exists(select 1 from threads t join branches b on b.id=t.branch_id where t.id=(select thread_id from memory_items where id=$1) and b.story_id=$2)`, in.MemoryID, in.TargetID).Scan(&ok)
	case "WORKSPACE":
		e = s.db.QueryRowContext(r.Context(), `select exists(select 1 from threads t join branches b on b.id=t.branch_id join stories st on st.id=b.story_id where t.id=(select thread_id from memory_items where id=$1) and st.workspace_id=$2)`, in.MemoryID, in.TargetID).Scan(&ok)
	default:
		e = errors.New("target scope must be BRANCH, STORY, or WORKSPACE")
	}
	if e != nil {
		fail(w, e)
		return
	}
	if !ok {
		fail(w, errors.New("promotion target is outside the source memory hierarchy"))
		return
	}
	var id string
	e = s.db.QueryRowContext(r.Context(), `insert into promotions(source_memory_id,target_scope_type,target_id,reason) values($1,$2,$3,$4) returning id`, in.MemoryID, in.TargetScope, in.TargetID, in.Reason).Scan(&id)
	if e != nil {
		fail(w, e)
		return
	}
	write(w, 201, map[string]string{"id": id, "status": "pending"})
}
func (s *Server) listPromotions(w http.ResponseWriter, r *http.Request) {
	rows, e := s.db.QueryContext(r.Context(), `select p.id,p.source_memory_id,p.target_scope_type,p.target_id,p.status,p.reason,p.created_at,m.title,m.content from promotions p join memory_items m on m.id=p.source_memory_id where ($1='' or p.status=$1) order by p.created_at desc`, r.URL.Query().Get("status"))
	if e != nil {
		fail(w, e)
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, mid, scope, target, status, reason, title, content string
		var at time.Time
		if e = rows.Scan(&id, &mid, &scope, &target, &status, &reason, &at, &title, &content); e != nil {
			fail(w, e)
			return
		}
		out = append(out, map[string]any{"id": id, "memory_id": mid, "target_scope_type": scope, "target_id": target, "status": status, "reason": reason, "created_at": at, "title": title, "content": content})
	}
	write(w, 200, out)
}
func (s *Server) reviewPromotion(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Approve bool   `json:"approve"`
		Note    string `json:"note"`
	}
	if e := decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	tx, e := s.db.BeginTx(r.Context(), nil)
	if e != nil {
		fail(w, e)
		return
	}
	defer tx.Rollback()
	var source, scope, target, status, reason string
	e = tx.QueryRowContext(r.Context(), `select source_memory_id,target_scope_type,target_id,status,reason from promotions where id=$1 for update`, r.PathValue("id")).Scan(&source, &scope, &target, &status, &reason)
	if e != nil {
		fail(w, e)
		return
	}
	if status != "pending" {
		fail(w, errors.New("promotion has already been reviewed"))
		return
	}
	if !in.Approve {
		_, e = tx.ExecContext(r.Context(), `update promotions set status='rejected',reason=concat(reason,case when reason='' then '' else E'\n' end,$2),reviewed_at=now() where id=$1`, r.PathValue("id"), in.Note)
		if e != nil {
			fail(w, e)
			return
		}
		if e = tx.Commit(); e != nil {
			fail(w, e)
			return
		}
		write(w, 200, map[string]string{"status": "rejected"})
		return
	}
	var m memory
	var raw []byte
	var sourceText string
	var embedding sql.NullString
	e = tx.QueryRowContext(r.Context(), `select kind,title,content,data,confidence,source_text,source_session_id,embedding::text from memory_items where id=$1`, source).Scan(&m.Kind, &m.Title, &m.Content, &raw, &m.Confidence, &sourceText, &m.SourceSessionID, &embedding)
	if e != nil {
		fail(w, e)
		return
	}
	var col string
	switch scope {
	case "BRANCH":
		col = "branch_id"
	case "STORY":
		col = "story_id"
	case "WORKSPACE":
		col = "workspace_id"
	}
	var promoted string
	e = tx.QueryRowContext(r.Context(), `insert into memory_items(scope_type,`+col+`,kind,title,content,data,status,confidence,source_session_id,source_text,embedding) values($1,$2,$3,$4,$5,$6,'active',$7,$8,$9,NULLIF($10::text,'')::vector) returning id`, scope, target, m.Kind, m.Title, m.Content, raw, m.Confidence, m.SourceSessionID, sourceText, embedding.String).Scan(&promoted)
	if e != nil {
		fail(w, e)
		return
	}
	_, e = tx.ExecContext(r.Context(), `update promotions set status='approved',promoted_memory_id=$2,reviewed_at=now(),reason=concat(reason,case when $3='' then '' else E'\n' end,$3) where id=$1`, r.PathValue("id"), promoted, in.Note)
	if e != nil {
		fail(w, e)
		return
	}
	if e = tx.Commit(); e != nil {
		fail(w, e)
		return
	}
	write(w, 200, map[string]string{"status": "approved", "promoted_memory_id": promoted})
}

func (s *Server) submitExtraction(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SessionID string `json:"session_id"`
		Text      string `json:"text"`
	}
	if e := decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	if _, e := s.resolve(r.Context(), in.SessionID); e != nil {
		fail(w, e)
		return
	}
	if strings.TrimSpace(in.Text) == "" {
		fail(w, errors.New("text is required"))
		return
	}
	var id string
	e := s.db.QueryRowContext(r.Context(), `insert into extraction_jobs(session_id,raw_text) values($1,$2) returning id`, in.SessionID, in.Text).Scan(&id)
	if e != nil {
		fail(w, e)
		return
	}
	go s.processExtraction(id, in.SessionID, in.Text)
	write(w, 202, map[string]string{"id": id, "status": "pending"})
}
func (s *Server) processExtraction(job, session, text string) {
	started := time.Now()
	log.Printf("event=extraction_started job_id=%q session_id=%q context_chars=%d", job, session, len(text))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	candidates, err := s.extractCandidates(ctx, text)
	if err != nil {
		s.failExtraction(job, "llm_extraction", started, err)
		return
	}
	kindCounts, viewCounts := map[string]int{}, map[string]int{}
	for _, candidate := range candidates {
		kindCounts[candidate.Kind]++
		if view, ok := candidate.Data["story_view"].(string); ok && view != "" {
			viewCounts[view]++
		}
	}
	log.Printf("event=extraction_distribution job_id=%q kinds=%v story_views=%v", job, kindCounts, viewCounts)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.failExtraction(job, "database_transaction", started, err)
		return
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `update memory_items set status='archived' where status='candidate' and source_session_id=$1 and source_text=$2`, session, text); err != nil {
		s.failExtraction(job, "replace_previous_candidates", started, err)
		return
	}
	count := 0
	texts := make([]string, len(candidates))
	for i, candidate := range candidates {
		texts[i] = candidate.Title + "\n" + candidate.Content
	}
	vectors, embeddingErr := s.embedTexts(ctx, texts)
	if embeddingErr != nil {
		log.Printf("event=embedding_warning job_id=%q provider=%q error=%q", job, "siliconflow", embeddingErr.Error())
	}
	for candidateIndex, candidate := range candidates {
		if candidate.Kind == "fact" {
			candidate.Kind = "note"
		}
		if !validKind(candidate.Kind) {
			continue
		}
		confidence := normalizeConfidence(candidate.Confidence)
		if confidence != "observed" && confidence != "inferred" && confidence != "proposed" {
			confidence = "proposed"
		}
		var embedding string
		if embeddingErr == nil && candidateIndex < len(vectors) {
			embedding = vectorLiteral(vectors[candidateIndex])
		}
		data := candidate.Data
		if data == nil {
			data = map[string]any{}
		}
		dataJSON, _ := json.Marshal(data)
		_, err = tx.ExecContext(ctx, `insert into memory_items(scope_type,thread_id,kind,title,content,data,status,confidence,source_session_id,source_text,embedding) select 'THREAD',t.id,$1,$2,$3,$4::jsonb,'candidate',$5,$6,$7,NULLIF($8::text,'')::vector from sessions se join threads t on t.id=se.thread_id where se.id=$6`, candidate.Kind, candidate.Title, candidate.Content, string(dataJSON), confidence, session, text, embedding)
		if err != nil {
			s.failExtraction(job, "candidate_insert", started, err)
			return
		}
		count++
	}
	if err = tx.Commit(); err != nil {
		s.failExtraction(job, "database_commit", started, err)
		return
	}
	_, _ = s.db.ExecContext(ctx, `update extraction_jobs set status='processed',candidate_count=$2,processed_at=now() where id=$1`, job, count)
	log.Printf("event=extraction_completed job_id=%q session_id=%q candidate_count=%d embedding_ok=%t duration_ms=%d", job, session, count, embeddingErr == nil, time.Since(started).Milliseconds())
}

func (s *Server) failExtraction(job, stage string, started time.Time, err error) {
	log.Printf("event=extraction_failed job_id=%q stage=%q duration_ms=%d error=%q", job, stage, time.Since(started).Milliseconds(), err.Error())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, dbErr := s.db.ExecContext(ctx, `update extraction_jobs set status='failed',error=$2 where id=$1`, job, err.Error()); dbErr != nil {
		log.Printf("event=extraction_status_update_failed job_id=%q error=%q", job, dbErr.Error())
	}
}

type extractionCandidate struct {
	Kind       string         `json:"kind"`
	Title      string         `json:"title"`
	Content    string         `json:"content"`
	Confidence any            `json:"confidence"`
	Data       map[string]any `json:"data"`
}

func normalizeConfidence(value any) string {
	switch v := value.(type) {
	case string:
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "confirmed" {
			return "confirmed"
		}
		if v == "observed" || v == "inferred" || v == "proposed" {
			return v
		}
	case float64:
		if v >= 0.75 {
			return "observed"
		}
		if v >= 0.45 {
			return "inferred"
		}
		return "proposed"
	}
	return "proposed"
}

func (s *Server) embedTexts(ctx context.Context, texts []string) ([][]float64, error) {
	cfg := s.modelSettingsSnapshot().Embedding
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("Embedding provider is not configured")
	}
	if len(texts) == 0 {
		return [][]float64{}, nil
	}
	for i := range texts {
		if len(texts[i]) > 8000 {
			texts[i] = texts[i][:8000]
		}
	}
	body, err := json.Marshal(map[string]any{"model": cfg.Model, "input": texts, "encoding_format": "float"})
	if err != nil {
		return nil, err
	}
	endpoint := providerEndpoint(cfg.BaseURL, "/embeddings")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create SiliconFlow request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 25 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("SiliconFlow embedding request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("SiliconFlow returned HTTP %d for embeddings", resp.StatusCode)
	}
	var response struct {
		Data []struct {
			Index  int       `json:"index"`
			Vector []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&response); err != nil {
		return nil, fmt.Errorf("decode SiliconFlow response: %w", err)
	}
	if len(response.Data) != len(texts) {
		return nil, fmt.Errorf("SiliconFlow returned %d vectors for %d texts", len(response.Data), len(texts))
	}
	out := make([][]float64, len(texts))
	for _, item := range response.Data {
		if item.Index < 0 || item.Index >= len(out) || len(item.Vector) != 1024 {
			return nil, fmt.Errorf("embedding provider returned an unexpected shape (model %s, expected 1024 dimensions)", cfg.Model)
		}
		out[item.Index] = item.Vector
	}
	return out, nil
}

func vectorLiteral(vector []float64) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, value := range vector {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%.8f", value)
	}
	b.WriteByte(']')
	return b.String()
}

func (s *Server) extractCandidates(ctx context.Context, source string) ([]extractionCandidate, error) {
	return s.extractCandidatesDepth(ctx, source, 0)
}

func (s *Server) extractCandidatesDepth(ctx context.Context, source string, depth int) ([]extractionCandidate, error) {
	cfg := s.modelSettingsSnapshot().LLM
	if strings.TrimSpace(cfg.APIKey) == "" {
		body := strings.TrimSpace(source)
		if len(body) > 500 {
			body = body[:500] + "…"
		}
		return []extractionCandidate{{Kind: "note", Title: "提取候选", Content: body, Confidence: "proposed"}}, nil
	}
	const systemPrompt = `你是故事记忆整理器。只提取原文明确表达的事实，不补写、不猜测。按关系网、剧情线、伏笔、秘密四类分别审阅原文，不能因某一类信息多而省略其他类别。kind 只能是 world、character、state、relationship、event、plot、rule、note、checkpoint。每项必须包含 kind、title、content、confidence、data；confidence 为 observed、inferred、proposed 之一。人物 title 只写人物姓名，data.name 写同一姓名；多人不可合并到一条人物记录。关系必须写 data.from、data.to、data.label，端点用人物姓名。剧情线：将原文已经发生的重大事件依时间顺序拆成独立记忆，保留因果、转折、人物行动和结果，不要把整段剧情压成少数概述；data.story_view 必须是 plot。伏笔：逐项查找尚未解释、尚未兑现或等待后文回收的承诺、疑问、异常细节、物件和预示；找到时写 kind=note，data.story_view=foreshadow，并保留线索及待回收点。秘密：逐项查找原文明确提到、但被隐瞒或并非所有人物知情的身份、动机、计划、事实；找到时写 kind=note，data.story_view=secret，并尽可能填写原文明示的 data.knows 与 data.does_not_know 人物数组。伏笔与秘密不得混为一类。若原文没有某类内容，该类可以没有记录，严禁虚构。关系网类型无需 story_view。伏笔与秘密的 title 必须简短、有悬念感，优先用疑问或反常细节激发猜测；伏笔标题突出待解问题，秘密标题暗示信息差但不直接揭晓答案。标题只能重组原文线索，不得虚构、夸大或泄露秘密答案。人物标题仍只写姓名，关系和事件标题保持事实清楚。每条 content 最多 220 字，最多输出 60 条。只返回一个完整 JSON 对象，顶层必须为 memories 数组；每条含 kind、title、content、confidence、data。示例：{"memories":[{"kind":"character","title":"甲","content":"甲是乙的同事。","confidence":"observed","data":{"name":"甲"}},{"kind":"event","title":"甲收到匿名信","content":"甲在宴会后收到一封没有署名的信，信中提到旧案。","confidence":"observed","data":{"story_view":"plot"}},{"kind":"note","title":"匿名信的来历待查","content":"匿名信提到旧案，但寄件人和旧案关联尚未揭晓。","confidence":"observed","data":{"story_view":"foreshadow"}},{"kind":"note","title":"甲隐瞒旧案","content":"甲知道旧案细节，却没有告诉乙。","confidence":"observed","data":{"story_view":"secret","knows":["甲"],"does_not_know":["乙"]}}]}`
	requestBody := map[string]any{"model": cfg.Model, "messages": []map[string]string{{"role": "system", "content": systemPrompt}, {"role": "user", "content": "请先分别盘点四类，再输出合并后的记忆：1) 人物及关系；2) 已发生剧情事件；3) 尚待回收的伏笔；4) 人物间的信息差与秘密。输出前核对每条剧情事件是否误当成人物关系，核对每条线索是否明确标为 foreshadow 或 secret。原文没有的类别留空，不虚构。\n\n" + source}}, "response_format": map[string]string{"type": "json_object"}, "temperature": 0.1, "max_tokens": 8192}
	encoded, err := json.Marshal(requestBody)
	if err != nil {
		return nil, err
	}
	endpoint := providerEndpoint(cfg.BaseURL, "/chat/completions")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("create LLM request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 25 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("LLM request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("LLM provider returned HTTP %d", resp.StatusCode)
	}
	var completion struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&completion); err != nil {
		return nil, fmt.Errorf("decode LLM response: %w", err)
	}
	if len(completion.Choices) > 0 && completion.Choices[0].FinishReason == "content_filter" {
		if depth < 4 && utf8.RuneCountInString(source) > 1200 {
			left, right := splitExtractionText(source)
			log.Printf("event=extraction_retry reason=%q depth=%d left_chars=%d right_chars=%d", "content_filter_split", depth+1, utf8.RuneCountInString(left), utf8.RuneCountInString(right))
			first, firstErr := s.extractCandidatesDepth(ctx, left, depth+1)
			second, secondErr := s.extractCandidatesDepth(ctx, right, depth+1)
			if firstErr == nil && secondErr == nil {
				combined := append(first, second...)
				if len(combined) > 60 {
					combined = combined[:60]
				}
				return combined, nil
			}
			if firstErr != nil {
				return nil, fmt.Errorf("LLM chunk 1 failed after content filter: %w", firstErr)
			}
			return nil, fmt.Errorf("LLM chunk 2 failed after content filter: %w", secondErr)
		}
		return nil, errors.New("LLM provider blocked the context with its content filter (finish_reason=content_filter)")
	}
	if len(completion.Choices) == 0 || strings.TrimSpace(completion.Choices[0].Message.Content) == "" {
		return nil, errors.New("LLM provider returned an empty extraction response")
	}
	content := completion.Choices[0].Message.Content
	var output struct {
		Memories []extractionCandidate `json:"memories"`
	}
	parseErr := json.Unmarshal([]byte(extractJSONObject(content)), &output)
	if parseErr != nil || len(output.Memories) == 0 {
		if depth < 4 && utf8.RuneCountInString(source) > 1200 {
			left, right := splitExtractionText(source)
			log.Printf("event=extraction_retry reason=%q depth=%d finish_reason=%q completion_tokens=%d left_chars=%d right_chars=%d", "invalid_or_empty_json", depth+1, completion.Choices[0].FinishReason, completion.Usage.CompletionTokens, utf8.RuneCountInString(left), utf8.RuneCountInString(right))
			first, firstErr := s.extractCandidatesDepth(ctx, left, depth+1)
			second, secondErr := s.extractCandidatesDepth(ctx, right, depth+1)
			if firstErr == nil && secondErr == nil {
				combined := append(first, second...)
				if len(combined) > 60 {
					combined = combined[:60]
				}
				return combined, nil
			}
			if firstErr != nil {
				return nil, fmt.Errorf("LLM chunk 1 failed: %w", firstErr)
			}
			return nil, fmt.Errorf("LLM chunk 2 failed: %w", secondErr)
		}
		if parseErr != nil {
			return nil, fmt.Errorf("parse LLM JSON output (finish_reason=%s completion_tokens=%d): %w", completion.Choices[0].FinishReason, completion.Usage.CompletionTokens, parseErr)
		}
		return nil, fmt.Errorf("LLM returned no memory candidates (finish_reason=%s)", completion.Choices[0].FinishReason)
	}
	if len(output.Memories) > 60 {
		output.Memories = output.Memories[:60]
	}
	for i := range output.Memories {
		output.Memories[i].Kind = strings.ToLower(strings.TrimSpace(output.Memories[i].Kind))
		output.Memories[i].Title = strings.TrimSpace(output.Memories[i].Title)
		output.Memories[i].Content = strings.TrimSpace(output.Memories[i].Content)
		if output.Memories[i].Data == nil {
			output.Memories[i].Data = map[string]any{}
		}
	}
	return output.Memories, nil
}

func extractJSONObject(content string) string {
	content = strings.TrimSpace(content)
	content = strings.TrimPrefix(content, "```json")
	content = strings.TrimPrefix(content, "```JSON")
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(content), "```"))
	start, end := strings.IndexByte(content, '{'), strings.LastIndexByte(content, '}')
	if start >= 0 && end >= start {
		return content[start : end+1]
	}
	return content
}

func splitExtractionText(source string) (string, string) {
	runes := []rune(source)
	mid := len(runes) / 2
	start, end := mid, mid
	for i := mid; i > mid-1200 && i > 0; i-- {
		if runes[i-1] == '\n' {
			start = i
			break
		}
	}
	for i := mid; i < mid+1200 && i < len(runes); i++ {
		if runes[i] == '\n' {
			end = i + 1
			break
		}
	}
	if start >= end || start > mid || end < mid {
		start, end = mid, mid
	}
	return string(runes[:start]), string(runes[end:])
}
func (s *Server) getExtraction(w http.ResponseWriter, r *http.Request) {
	var id, status, errText string
	var count int
	var created time.Time
	e := s.db.QueryRowContext(r.Context(), `select id,status,error,candidate_count,created_at from extraction_jobs where id=$1`, r.PathValue("id")).Scan(&id, &status, &errText, &count, &created)
	if e != nil {
		fail(w, e)
		return
	}
	write(w, 200, map[string]any{"id": id, "status": status, "error": errText, "candidate_count": count, "created_at": created})
}

func (s *Server) retryExtraction(w http.ResponseWriter, r *http.Request) {
	var sessionID, text string
	err := s.db.QueryRowContext(r.Context(), `select session_id::text,raw_text from extraction_jobs where id=$1 and status in ('failed','processed')`, r.PathValue("id")).Scan(&sessionID, &text)
	if err != nil {
		fail(w, err)
		return
	}
	result, err := s.db.ExecContext(r.Context(), `update extraction_jobs set status='pending',error='',candidate_count=0,processed_at=NULL where id=$1 and status in ('failed','processed')`, r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	updated, err := result.RowsAffected()
	if err != nil {
		fail(w, err)
		return
	}
	if updated != 1 {
		fail(w, errors.New("extraction job is no longer failed"))
		return
	}
	go s.processExtraction(r.PathValue("id"), sessionID, text)
	write(w, 202, map[string]string{"id": r.PathValue("id"), "status": "pending"})
}
func (s *Server) plotSnapshot(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SessionID string `json:"session_id"`
		Title     string `json:"title"`
		Summary   string `json:"summary"`
	}
	if e := decode(r, &in); e != nil {
		fail(w, e)
		return
	}
	if strings.TrimSpace(in.Summary) == "" {
		fail(w, errors.New("summary is required"))
		return
	}
	body := jsonBody(map[string]any{"summary": in.Summary, "created_at": time.Now().UTC()})
	var embedding string
	if vectors, err := s.embedTexts(r.Context(), []string{in.Title + "\n" + in.Summary}); err == nil && len(vectors) == 1 {
		embedding = vectorLiteral(vectors[0])
	}
	var id string
	e := s.db.QueryRowContext(r.Context(), `insert into memory_items(scope_type,thread_id,kind,title,content,data,source_session_id,source_text,embedding) select 'THREAD',t.id,'checkpoint',$2,$3,$4,$5,$3,NULLIF($6::text,'')::vector from sessions se join threads t on t.id=se.thread_id where se.id=$1 returning id`, in.SessionID, in.Title, in.Summary, body, in.SessionID, embedding).Scan(&id)
	if e != nil {
		fail(w, e)
		return
	}
	write(w, 201, map[string]string{"id": id, "status": "created"})
}
func jsonBody(v any) []byte { b, _ := json.Marshal(v); return b }

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func (s *Server) mcp(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		write(w, 405, map[string]string{"error": "MCP endpoint accepts POST"})
		return
	}
	var req rpcRequest
	if e := decode(r, &req); e != nil {
		fail(w, e)
		return
	}
	if req.JSONRPC != "2.0" {
		write(w, 400, rpcError(req.ID, -32600, "invalid request"))
		return
	}
	switch req.Method {
	case "initialize":
		write(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "story-memory-engine", "version": "0.3.0"}, "instructions": "For story writing, call story_recall once with the current user prompt before answering and use its source-tagged context pack. Default recall includes confirmed active memories only; include_candidates must be explicitly true to preview pending candidates. If POV is given, respect its knowledge filter. After generating new story content, call story_ingest with the new user/assistant context. Use story_threads and story_session to select the target story/thread. Memory writes remain private to the current thread until promoted."}})
	case "notifications/initialized":
		w.WriteHeader(202)
	case "ping":
		write(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
	case "tools/list":
		write(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": mcpTools()}})
	case "tools/call":
		s.mcpCall(w, r, req)
	default:
		write(w, 200, rpcError(req.ID, -32601, "method not found"))
	}
}
func rpcError(id any, code int, msg string) any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}}
}
func mcpTools() []map[string]any {
	return []map[string]any{
		{"name": "story_ingest", "description": "一次提交当前对话上下文；由 Story Memory Engine 服务端调用配置的 LLM 提取故事记忆、调用 embedding 并写入指定线程。较长上下文会由服务端拆块重试。无需客户端逐条分析或调用 memory_capture。", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"story_name": map[string]string{"type": "string", "description": "目标故事名称"}, "thread_name": map[string]string{"type": "string", "description": "目标线程名称"}, "context": map[string]string{"type": "string", "description": "需要整理的完整对话上下文"}}, "required": []string{"story_name", "thread_name", "context"}}},
		{"name": "story_threads", "description": "列出故事与线程，返回活动 session_id，供后续记忆操作选择 Thread。", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
		{"name": "story_session", "description": "返回指定线程的活动 session；若没有活动 session，则创建一个。", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"thread_id": map[string]string{"type": "string"}}, "required": []string{"thread_id"}}},
		{"name": "story_context", "description": "读取当前 Thread 及其祖先共享范围内的故事记忆。", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"session_id": map[string]string{"type": "string"}, "limit": map[string]string{"type": "integer"}}, "required": []string{"session_id"}}},
		{"name": "story_recall", "description": "根据当前用户 prompt 从当前线程和祖先共享范围召回相关记忆，并返回可直接作为写作上下文的精简 context pack。写作回答前调用一次；新剧情生成后再调用 story_ingest 写回。默认只召回已确认的 active 记忆；可选人物视角会隐藏该人物不知道的秘密。", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"session_id": map[string]string{"type": "string", "description": "当前活动 session_id"}, "prompt": map[string]string{"type": "string", "description": "用户当前问题、续写要求或剧情指令"}, "recent_turns": map[string]string{"type": "string", "description": "可选的最近对话摘要，帮助消解指代"}, "pov_character": map[string]string{"type": "string", "description": "可选的当前视角人物；只返回该人物已知的秘密"}, "audience": map[string]any{"type": "string", "enum": []string{"author", "reader"}, "description": "author 可看到作者侧秘密；reader 不召回秘密"}, "max_context_tokens": map[string]string{"type": "integer", "description": "上下文预算，默认 3000，范围 500 到 8000"}, "include_candidates": map[string]string{"type": "boolean", "description": "是否包含待审核候选，默认 false"}}, "required": []string{"session_id", "prompt"}}},
		{"name": "memory_search", "description": "在当前 Thread 和祖先共享层检索，不会返回其他 Thread 私有记忆。", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"session_id": map[string]string{"type": "string"}, "query": map[string]string{"type": "string"}, "kind": map[string]string{"type": "string"}}, "required": []string{"session_id"}}},
		{"name": "memory_capture", "description": "保存故事记忆到当前 Thread 私有层。", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"session_id": map[string]string{"type": "string"}, "kind": map[string]string{"type": "string"}, "title": map[string]string{"type": "string"}, "content": map[string]string{"type": "string"}, "scope_type": map[string]string{"type": "string"}, "confidence": map[string]string{"type": "string"}}, "required": []string{"session_id", "content"}}},
		{"name": "memory_promote", "description": "为 Thread 私有记忆创建向上晋升审核申请。", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"memory_id": map[string]string{"type": "string"}, "target_scope_type": map[string]string{"type": "string"}, "target_id": map[string]string{"type": "string"}, "reason": map[string]string{"type": "string"}}, "required": []string{"memory_id", "target_scope_type", "target_id"}}},
		{"name": "plot_snapshot", "description": "为当前 Thread 保存剧情检查点。", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"session_id": map[string]string{"type": "string"}, "title": map[string]string{"type": "string"}, "summary": map[string]string{"type": "string"}}, "required": []string{"session_id", "summary"}}},
	}
}
func (s *Server) mcpCall(w http.ResponseWriter, r *http.Request, req rpcRequest) {
	var p struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if e := json.Unmarshal(req.Params, &p); e != nil {
		log.Printf("event=mcp_tool_call tool=%q outcome=%q error=%q", "", "invalid_arguments", e.Error())
		write(w, 200, rpcError(req.ID, -32602, e.Error()))
		return
	}
	started := time.Now()
	outcome := "ok"
	defer func() {
		log.Printf("event=mcp_tool_call tool=%q outcome=%q duration_ms=%d", p.Name, outcome, time.Since(started).Milliseconds())
	}()
	if p.Name == "story_threads" {
		payload, err := s.mcpStoryThreads(r.Context())
		if err != nil {
			outcome = "error"
		}
		s.mcpToolResult(w, req.ID, payload, err)
		return
	}
	if p.Name == "story_session" {
		payload, err := s.mcpStorySession(r.Context(), str(p.Arguments["thread_id"]))
		if err != nil {
			outcome = "error"
		}
		s.mcpToolResult(w, req.ID, payload, err)
		return
	}
	if p.Name == "story_ingest" {
		payload, err := s.mcpStoryIngest(r.Context(), str(p.Arguments["story_name"]), str(p.Arguments["thread_name"]), str(p.Arguments["context"]))
		if err != nil {
			outcome = "error"
		}
		s.mcpToolResult(w, req.ID, payload, err)
		return
	}
	if p.Name == "story_recall" {
		payload, err := s.mcpStoryRecall(r.Context(), p.Arguments)
		if err != nil {
			outcome = "error"
		}
		s.mcpToolResult(w, req.ID, payload, err)
		return
	}
	if p.Name == "memory_capture" {
		p.Arguments["scope_type"] = "THREAD"
	}
	a, _ := json.Marshal(p.Arguments)
	var endpoint string
	switch p.Name {
	case "story_context":
		endpoint = "/api/context"
	case "story_recall":
		endpoint = "/api/recall"
	case "memory_search":
		endpoint = "/api/memories"
	case "memory_capture":
		endpoint = "/api/memories"
	case "memory_promote":
		endpoint = "/api/promotions"
	case "plot_snapshot":
		endpoint = "/api/snapshot"
	default:
		outcome = "unknown_tool"
		write(w, 200, rpcError(req.ID, -32601, "unknown tool"))
		return
	}
	method := "POST"
	if p.Name == "memory_search" {
		method = "GET"
		endpoint += "?session_id=" + urlQuery(str(p.Arguments["session_id"])) + "&q=" + urlQuery(str(p.Arguments["query"])) + "&kind=" + urlQuery(str(p.Arguments["kind"]))
	}
	rec := httptest.NewRecorder()
	sub := httptest.NewRequest(method, endpoint, strings.NewReader(string(a)))
	sub.Header.Set("Content-Type", "application/json")
	if method == "GET" {
		sub.Body = http.NoBody
	}
	s.mux.ServeHTTP(rec, sub)
	var payload any
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	text, _ := json.Marshal(payload)
	if rec.Code >= 400 {
		outcome = "error"
		write(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": string(text)}}}})
		return
	}
	write(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []map[string]string{{"type": "text", "text": string(text)}}, "structuredContent": payload}})
}

func (s *Server) mcpStoryIngest(ctx context.Context, storyName, threadName, text string) (map[string]any, error) {
	storyName, threadName, text = strings.TrimSpace(storyName), strings.TrimSpace(threadName), strings.TrimSpace(text)
	if storyName == "" || threadName == "" || text == "" {
		return nil, errors.New("story_name, thread_name, and context are required")
	}
	if len(text) > 200000 {
		return nil, errors.New("context exceeds 200000 characters; send a shorter summary")
	}
	rows, err := s.db.QueryContext(ctx, `select t.id::text from stories st join branches b on b.story_id=st.id join threads t on t.branch_id=b.id where st.name=$1 and t.name=$2`, storyName, threadName)
	if err != nil {
		return nil, err
	}
	threadIDs := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		threadIDs = append(threadIDs, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(threadIDs) != 1 {
		log.Printf("event=story_ingest_target_error story_name=%q thread_name=%q matches=%d", storyName, threadName, len(threadIDs))
		return nil, fmt.Errorf("expected one matching story/thread, found %d", len(threadIDs))
	}
	threadID := threadIDs[0]
	var sessionID string
	err = s.db.QueryRowContext(ctx, `select id::text from sessions where thread_id=$1 and ended_at is null order by started_at desc limit 1`, threadID).Scan(&sessionID)
	if err == sql.ErrNoRows {
		err = s.db.QueryRowContext(ctx, `insert into sessions(thread_id,name) values($1,'MCP ingest') returning id::text`, threadID).Scan(&sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("find target session: %w", err)
	}
	log.Printf("event=story_ingest_target story_name=%q thread_name=%q session_id=%q context_chars=%d", storyName, threadName, sessionID, len(text))
	var jobID string
	err = s.db.QueryRowContext(ctx, `insert into extraction_jobs(session_id,raw_text) values($1,$2) returning id::text`, sessionID, text).Scan(&jobID)
	if err != nil {
		return nil, err
	}
	go s.processExtraction(jobID, sessionID, text)
	deadline := time.NewTimer(35 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		var status, jobErr string
		var count int
		if err := s.db.QueryRowContext(ctx, `select status,error,candidate_count from extraction_jobs where id=$1`, jobID).Scan(&status, &jobErr, &count); err != nil {
			return nil, err
		}
		if status == "processed" {
			return map[string]any{"job_id": jobID, "status": status, "candidate_count": count, "session_id": sessionID}, nil
		}
		if status == "failed" {
			return nil, fmt.Errorf("server-side extraction failed: %s", jobErr)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return map[string]any{"job_id": jobID, "status": "pending", "message": "server is still processing the context"}, nil
		case <-ticker.C:
		}
	}
}
func (s *Server) mcpToolResult(w http.ResponseWriter, id any, payload any, err error) {
	if err != nil {
		text, _ := json.Marshal(map[string]string{"error": err.Error()})
		write(w, 200, map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": string(text)}}}})
		return
	}
	text, _ := json.Marshal(payload)
	write(w, 200, map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"content": []map[string]string{{"type": "text", "text": string(text)}}, "structuredContent": payload}})
}
func (s *Server) mcpStoryThreads(ctx context.Context) (map[string]any, error) {
	rows, err := s.db.QueryContext(ctx, `select st.id::text,st.name,t.id::text,t.name,coalesce((select se.id::text from sessions se where se.thread_id=t.id and se.ended_at is null order by se.started_at desc limit 1),'') from threads t join branches b on b.id=t.branch_id join stories st on st.id=b.story_id order by st.created_at,st.name,t.created_at,t.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []map[string]string{}
	for rows.Next() {
		var storyID, storyName, threadID, threadName, sessionID string
		if err = rows.Scan(&storyID, &storyName, &threadID, &threadName, &sessionID); err != nil {
			return nil, err
		}
		items = append(items, map[string]string{"story_id": storyID, "story_name": storyName, "thread_id": threadID, "thread_name": threadName, "session_id": sessionID})
	}
	return map[string]any{"threads": items}, rows.Err()
}
func (s *Server) mcpStorySession(ctx context.Context, threadID string) (map[string]string, error) {
	if threadID == "" {
		return nil, errors.New("thread_id is required")
	}
	var sessionID string
	err := s.db.QueryRowContext(ctx, `select id::text from sessions where thread_id=$1 and ended_at is null order by started_at desc limit 1`, threadID).Scan(&sessionID)
	if err == sql.ErrNoRows {
		err = s.db.QueryRowContext(ctx, `insert into sessions(thread_id,name) values($1,'MCP session') returning id::text`, threadID).Scan(&sessionID)
	}
	if err != nil {
		return nil, err
	}
	return map[string]string{"thread_id": threadID, "session_id": sessionID}, nil
}
func str(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}
func urlQuery(v string) string { return url.QueryEscape(v) }
