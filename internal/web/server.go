package web

import (
	"encoding/json"
	"net/http"
	"strconv"

	"memfarm/internal/sim"
)

// Server 持有一个可步进的模拟引擎，向网页提供实时数据。
type Server struct {
	eng *sim.Engine
	mux *http.ServeMux
}

func New(eng *sim.Engine) *Server {
	s := &Server{eng: eng, mux: http.NewServeMux()}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/snapshot", s.snapshot)
	s.mux.HandleFunc("GET /api/vm/", s.vmPages)
	s.mux.HandleFunc("GET /api/idle", s.idle)
	s.mux.HandleFunc("GET /api/splits", s.splits)
	s.mux.HandleFunc("POST /api/step", s.step)
	s.mux.HandleFunc("POST /api/admit", s.admit)
	s.mux.HandleFunc("GET /api/report", s.report)
	s.mux.Handle("GET /", http.FileServer(http.Dir("web/static")))
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.eng.Snapshot())
}

func (s *Server) idle(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.eng.BuildIdleReports())
}

func (s *Server) splits(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.eng.Snapshot().SplitBasis)
}

func (s *Server) report(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, s.eng.BuildReport())
}

// vmPages 解析 /api/vm/{id}?offset=&limit= 返回单台 VM 页表。
func (s *Server) vmPages(w http.ResponseWriter, r *http.Request) {
	idStr := r.URL.Path[len("/api/vm/"):]
	vmID, err := strconv.Atoi(idStr)
	if err != nil {
		http.Error(w, "bad vm id", http.StatusBadRequest)
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 128
	}
	writeJSON(w, s.eng.VMPages(vmID, offset, limit))
}

// step 推进模拟若干 tick（默认 200），供网页单步/连续播放。
func (s *Server) step(w http.ResponseWriter, r *http.Request) {
	ticks := 200
	if t := r.URL.Query().Get("ticks"); t != "" {
		if n, err := strconv.Atoi(t); err == nil && n > 0 {
			ticks = n
		}
	}
	target := s.eng.Now + int64(ticks)
	if target > s.eng.Cfg.Ticks {
		target = s.eng.Cfg.Ticks
	}
	s.eng.AdvanceTo(target)
	writeJSON(w, map[string]any{"now": s.eng.Now, "done": s.eng.Now >= s.eng.Cfg.Ticks})
}

// admit 评估并尝试开一台新 VM（需求7 的网页入口）。
func (s *Server) admit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Tier string `json:"tier"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	var tier sim.Tier
	for _, t := range sim.DefaultTiers() {
		if t.Name == req.Tier {
			tier = t
			break
		}
	}
	if tier.Name == "" {
		http.Error(w, "unknown tier", http.StatusBadRequest)
		return
	}
	plan := s.eng.EvaluateAdmission(tier.BookedPages)
	out := map[string]any{"plan": plan}
	if plan.Admitted {
		vm := s.eng.AddVM("admitted-"+tier.Name, tier)
		out["vmId"] = vm.ID
	}
	writeJSON(w, out)
}
