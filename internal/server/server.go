package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"spin-hud/internal/db"
	"spin-hud/internal/fit"
	"spin-hud/internal/session"
	"spin-hud/internal/strava"
	"spin-hud/internal/workout"
)

var (
	titleCache   = make(map[string]string)
	titleCacheMu sync.RWMutex
	httpClient   = &http.Client{Timeout: 4 * time.Second}
)

type Server struct {
	State        *session.State
	indexHTML    string
	launcherHTML string
	Strava       *strava.Client
	DB           *db.DB
	LANPIN       string

	hubMu          sync.Mutex
	subscribers    map[chan []byte]struct{}
	lastSavedStart time.Time
	lastSavedID    int64
	saveMu         sync.Mutex
}

// New builds the HTTP handler set; indexHTML is the embedded UI, launcherHTML is the start page.
func New(state *session.State, indexHTML, launcherHTML string, sc *strava.Client, database *db.DB, lanPIN string) *Server {
	s := &Server{
		State:        state,
		indexHTML:    indexHTML,
		launcherHTML: launcherHTML,
		Strava:       sc,
		DB:           database,
		LANPIN:       lanPIN,
		subscribers:  make(map[chan []byte]struct{}),
	}
	go s.runBroadcaster()
	go s.runCheckpointer()
	return s
}

func (s *Server) runBroadcaster() {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		s.hubMu.Lock()
		numSubs := len(s.subscribers)
		s.hubMu.Unlock()
		if numSubs == 0 {
			continue
		}

		snap := s.State.GetSnapshot()
		data, err := json.Marshal(snap)
		if err != nil {
			continue
		}
		msg := []byte(fmt.Sprintf("data: %s\n\n", data))

		s.hubMu.Lock()
		for ch := range s.subscribers {
			select {
			case ch <- msg:
			default:
			}
		}
		s.hubMu.Unlock()
	}
}

func (s *Server) runCheckpointer() {
	if s.DB == nil {
		return
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		s.saveMu.Lock()
		snap := s.State.GetSnapshot()
		if snap.IsRunning && snap.ElapsedSec >= 5 {
			if err := s.DB.CheckpointActiveSession(snap, s.State.WorkoutStartWall(), s.State.WorkoutEndWall(), s.State.GetTrackpoints(), snap.WorkoutName); err != nil {
				log.Printf("[CHECKPOINT ERROR] Failed to update active session checkpoint: %v", err)
			}
		}
		s.saveMu.Unlock()
	}
}

func (s *Server) checkAuth(r *http.Request) bool {
	if s.LANPIN == "" {
		return true
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if host == "127.0.0.1" || host == "::1" || host == "localhost" || host == "" {
		return true
	}
	// Check PIN header or cookie
	pin := r.Header.Get("X-PIN")
	if pin == s.LANPIN {
		return true
	}
	cookie, err := r.Cookie("spin_pin")
	if err == nil && cookie.Value == s.LANPIN {
		return true
	}
	return false
}

func (s *Server) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkAuth(r) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]any{
				"ok":    false,
				"error": "Pairing PIN required for LAN control",
				"lan":   true,
			})
			return
		}
		next(w, r)
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/launcher", s.handleLauncher)
	mux.HandleFunc("/api/telemetry", s.handleTelemetry)
	mux.HandleFunc("/api/workout/export.tcx", s.handleTCXExport)
	mux.HandleFunc("/api/workout/export.fit", s.handleFITExport)
	mux.HandleFunc("/api/workout/reset", s.authMiddleware(s.handleReset))
	mux.HandleFunc("/api/workout/finish", s.authMiddleware(s.handleFinish))
	mux.HandleFunc("/api/workout/toggle", s.authMiddleware(s.handleToggle))
	mux.HandleFunc("/api/settings", s.authMiddleware(s.handleSettings))
	mux.HandleFunc("/api/knob", s.authMiddleware(s.handleKnob))
	mux.HandleFunc("/api/youtube/title", s.handleYouTubeTitle)

	// Auth & LAN PIN
	mux.HandleFunc("/api/auth/pin", s.handleAuthPIN)

	// History
	mux.HandleFunc("/api/history", s.handleHistory)
	mux.HandleFunc("/api/history/", s.handleHistorySubroutes)

	// Workouts
	mux.HandleFunc("/api/workouts", s.handleWorkouts)
	mux.HandleFunc("/api/workouts/import", s.authMiddleware(s.handleWorkoutImport))
	mux.HandleFunc("/api/workouts/", s.handleWorkoutSubroutes)

	// Sensor Health
	mux.HandleFunc("/api/sensors/status", s.handleSensorsStatus)

	// Strava
	mux.HandleFunc("/api/strava/status", s.handleStravaStatus)
	mux.HandleFunc("/api/strava/login", s.handleStravaLogin)
	mux.HandleFunc("/api/strava/callback", s.handleStravaCallback)
	mux.HandleFunc("/api/strava/disconnect", s.authMiddleware(s.handleStravaDisconnect))
	mux.HandleFunc("/api/strava/upload", s.authMiddleware(s.handleStravaUpload))

	return mux
}

func isDevMode() bool {
	return os.Getenv("SPIN_HUD_DEV") == "1"
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && !strings.HasPrefix(r.URL.Path, "/index.html") {
		http.NotFound(w, r)
		return
	}
	html := s.indexHTML
	if isDevMode() {
		if data, err := os.ReadFile("web/index.html"); err == nil && len(data) > 0 {
			html = string(data)
		}
	}
	rendered := strings.ReplaceAll(html, "__PLAYLIST_ID__", s.State.GetPlaylistID())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(rendered))
}

func (s *Server) handleLauncher(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/launcher" && !strings.HasPrefix(r.URL.Path, "/launcher.html") {
		http.NotFound(w, r)
		return
	}
	html := s.launcherHTML
	if isDevMode() {
		if data, err := os.ReadFile("web/launcher.html"); err == nil && len(data) > 0 {
			html = string(data)
		}
	}
	lanOn := "false"
	pin := ""
	if s.LANPIN != "" {
		lanOn = "true"
		// P1 Security: Only disclose the pairing PIN to localhost/console or an authenticated session
		if s.checkAuth(r) {
			pin = s.LANPIN
		}
	}
	rendered := strings.ReplaceAll(html, "__LAN__", lanOn)
	rendered = strings.ReplaceAll(rendered, "__PIN__", pin)
	rendered = strings.ReplaceAll(rendered, "__PLAYLIST_ID__", s.State.GetPlaylistID())

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(rendered))
}

func (s *Server) handleAuthPIN(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		PIN string `json:"pin"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	w.Header().Set("Content-Type", "application/json")
	if s.LANPIN == "" || strings.TrimSpace(req.PIN) == s.LANPIN {
		http.SetCookie(w, &http.Cookie{
			Name:     "spin_pin",
			Value:    s.LANPIN,
			Path:     "/",
			Expires:  time.Now().Add(30 * 24 * time.Hour),
			SameSite: http.SameSiteLaxMode,
		})
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "authenticated": true})
		return
	}
	w.WriteHeader(http.StatusUnauthorized)
	json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "Invalid PIN"})
}

// handleTelemetry streams the workout snapshot as SSE at 5Hz.
func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	snap := s.State.GetSnapshot()
	if data, err := json.Marshal(snap); err == nil {
		fmt.Fprintf(w, "data: %s\n\n", data)
		fl.Flush()
	}

	ch := make(chan []byte, 16)
	s.hubMu.Lock()
	s.subscribers[ch] = struct{}{}
	s.hubMu.Unlock()

	defer func() {
		s.hubMu.Lock()
		delete(s.subscribers, ch)
		s.hubMu.Unlock()
	}()

	for {
		select {
		case <-r.Context().Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if _, err := w.Write(msg); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

func (s *Server) handleTCXExport(w http.ResponseWriter, r *http.Request) {
	tcx := session.GenerateTCX(s.State)
	ts := s.State.WorkoutStartWall().Format("20060102_150405")
	w.Header().Set("Content-Type", "application/vnd.garmin.tcx+xml")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"spin_workout_%s.tcx\"", ts))
	fmt.Fprint(w, tcx)
}

func (s *Server) handleFITExport(w http.ResponseWriter, r *http.Request) {
	snap := s.State.GetSnapshot()
	pts := s.State.GetTrackpoints()
	var fitPts []fit.Trackpoint
	for _, p := range pts {
		fitPts = append(fitPts, fit.Trackpoint{
			Time:      p.Time,
			HR:        p.HR,
			Cadence:   p.Cadence,
			SpeedMps:  p.SpeedMps,
			DistanceM: p.DistM,
			Watts:     p.Watts,
		})
	}
	avgHR := 0
	if snap.AvgHR != nil {
		avgHR = *snap.AvgHR
	}
	maxHR := 0
	if snap.MaxHR != nil {
		maxHR = *snap.MaxHR
	}
	avgCad := 0
	if snap.AvgCadence != nil {
		avgCad = *snap.AvgCadence
	}
	maxCad := 0
	if snap.MaxCadence != nil {
		maxCad = *snap.MaxCadence
	}
	avgSpd := 0.0
	if snap.AvgSpeedMPH != nil {
		avgSpd = *snap.AvgSpeedMPH * 0.44704
	}
	maxSpd := 0.0
	if snap.MaxSpeedMPH != nil {
		maxSpd = *snap.MaxSpeedMPH * 0.44704
	}
	avgWatts := 0
	if snap.AvgWatts != nil {
		avgWatts = *snap.AvgWatts
	}
	maxWatts := 0
	if snap.MaxWatts != nil {
		maxWatts = *snap.MaxWatts
	}

	act := fit.ActivityData{
		StartTime:   s.State.WorkoutStartWall(),
		EndTime:     s.State.WorkoutEndWall(),
		ElapsedSec:  snap.ElapsedSec,
		DistanceM:   snap.DistanceKm * 1000.0,
		Calories:    snap.Calories,
		AvgHR:       avgHR,
		MaxHR:       maxHR,
		AvgCadence:  avgCad,
		MaxCadence:  maxCad,
		AvgSpeedMps: avgSpd,
		MaxSpeedMps: maxSpd,
		AvgWatts:    avgWatts,
		MaxWatts:    maxWatts,
		Trackpoints: fitPts,
	}

	data, err := fit.EncodeActivity(act)
	if err != nil {
		http.Error(w, fmt.Sprintf("FIT export failed: %v", err), http.StatusInternalServerError)
		return
	}
	ts := s.State.WorkoutStartWall().Format("20060102_150405")
	w.Header().Set("Content-Type", "application/vnd.ant.fit")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"spin_workout_%s.fit\"", ts))
	w.Write(data)
}

func (s *Server) autoSaveCurrentRide() (int64, error) {
	snap := s.State.GetSnapshot()
	if snap.ElapsedSec < 5 {
		return 0, nil // ignore accidental momentary restarts under 5s
	}
	if s.DB == nil {
		return 0, errors.New("database storage unavailable")
	}
	start := s.State.WorkoutStartWall()
	s.hubMu.Lock()
	if !s.lastSavedStart.IsZero() && s.lastSavedStart.Equal(start) {
		lastID := s.lastSavedID
		s.hubMu.Unlock()
		return lastID, nil
	}
	s.hubMu.Unlock()

	end := s.State.WorkoutEndWall()
	pts := s.State.GetTrackpoints()
	name := snap.WorkoutName
	if name == "" {
		name = "Spin Ride"
	}
	rideID, err := s.DB.SaveRideAndClearCheckpoint(snap, start, end, pts, name)
	if err != nil {
		return 0, err
	}

	s.hubMu.Lock()
	s.lastSavedStart = start
	s.lastSavedID = rideID
	s.hubMu.Unlock()

	return rideID, nil
}

func (s *Server) handleFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.State.PauseWorkoutTimer()
	rideID, err := s.autoSaveCurrentRide()
	snap := s.State.GetSnapshot()
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]any{
			"ok":            false,
			"saved":         false,
			"ride_id":       0,
			"elapsed_sec":   snap.ElapsedSec,
			"calories":      snap.Calories,
			"distance_mi":   snap.DistanceMi,
			"distance_km":   snap.DistanceKm,
			"avg_hr":        snap.AvgHR,
			"max_hr":        snap.MaxHR,
			"avg_cadence":   snap.AvgCadence,
			"max_cadence":   snap.MaxCadence,
			"avg_speed_mph": snap.AvgSpeedMPH,
			"max_speed_mph": snap.MaxSpeedMPH,
			"avg_watts":     snap.AvgWatts,
			"max_watts":     snap.MaxWatts,
			"workout_name":  snap.WorkoutName,
			"error":         err.Error(),
		})
		return
	}

	json.NewEncoder(w).Encode(map[string]any{
		"ok":            true,
		"saved":         rideID > 0,
		"ride_id":       rideID,
		"elapsed_sec":   snap.ElapsedSec,
		"calories":      snap.Calories,
		"distance_mi":   snap.DistanceMi,
		"distance_km":   snap.DistanceKm,
		"avg_hr":        snap.AvgHR,
		"max_hr":        snap.MaxHR,
		"avg_cadence":   snap.AvgCadence,
		"max_cadence":   snap.MaxCadence,
		"avg_speed_mph": snap.AvgSpeedMPH,
		"max_speed_mph": snap.MaxSpeedMPH,
		"avg_watts":     snap.AvgWatts,
		"max_watts":     snap.MaxWatts,
		"workout_name":  snap.WorkoutName,
		"error":         "",
	})
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	force := r.URL.Query().Get("force") == "true"
	rideID, err := s.autoSaveCurrentRide()
	if err != nil && !force {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]any{
			"ok":      false,
			"saved":   false,
			"ride_id": 0,
			"error":   fmt.Sprintf("auto-save failed before reset: %v (pass ?force=true to discard)", err),
		})
		return
	}

	s.State.ResetWorkout()
	if s.DB != nil {
		_ = s.DB.ClearActiveSession()
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"saved":   rideID > 0,
		"ride_id": rideID,
	})
}

func (s *Server) handleToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	running := s.State.ToggleWorkoutTimer()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"running":%t}`, running)
}

func (s *Server) handleKnob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var data map[string]any
	_ = json.NewDecoder(r.Body).Decode(&data)
	if v, ok := data["knob"]; ok {
		s.State.SetKnob(strings.ToLower(strings.TrimSpace(fmt.Sprint(v))))
	} else if v, ok := data["dir"]; ok {
		dir := strings.ToLower(strings.TrimSpace(fmt.Sprint(v)))
		s.State.NudgeKnob(dir == "tighten" || dir == "up" || dir == "+")
	}
	name, label, turns := s.State.KnobSnapshot()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":         true,
		"knob":       name,
		"knob_label": label,
		"knob_turns": turns,
	})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		cur := s.State.GetSettings()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"ok":              true,
			"playlist_id":     cur.PlaylistID,
			"wheel_circ_mm":   math.Round(cur.WheelCircM * 1000),
			"wheel_circ_m":    cur.WheelCircM,
			"max_hr":          cur.MaxHR,
			"rider_weight_kg": cur.RiderWeightKg,
			"workout_name":    cur.WorkoutName,
		})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var data map[string]any
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, err.Error())
		return
	}
	var errs []string

	cur := s.State.GetSettings()
	newPl := cur.PlaylistID
	if v, ok := data["playlist_id"]; ok {
		pl := session.ExtractPlaylistID(fmt.Sprint(v))
		if pl != "" {
			newPl = pl
		} else {
			errs = append(errs, "Playlist ID cannot be empty")
		}
	}

	newCirc := cur.WheelCircM
	if v, ok := data["wheel_circ_mm"]; ok {
		if f, ok2 := toFloat(v); ok2 && f >= 500 && f <= 3500 {
			newCirc = f / 1000.0
		} else {
			errs = append(errs, "Wheel circumference must be between 500mm and 3500mm")
		}
	}

	newMaxHR := cur.MaxHR
	if v, ok := data["max_hr"]; ok {
		if n, ok2 := toInt(v); ok2 && n >= 80 && n <= 240 {
			newMaxHR = n
		} else {
			errs = append(errs, "Max HR must be between 80 and 240 BPM")
		}
	}

	newWeight := cur.RiderWeightKg
	if v, ok := data["rider_weight_kg"]; ok {
		if f, ok2 := toFloat(v); ok2 && f >= 30.0 && f <= 250.0 {
			newWeight = f
		} else {
			errs = append(errs, "Rider weight must be between 30kg and 250kg")
		}
	}

	if len(errs) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "errors": errs})
		return
	}

	if s.DB != nil {
		settingsMap := map[string]string{
			"playlist_id":     newPl,
			"wheel_circ_m":    fmt.Sprintf("%f", newCirc),
			"max_hr":          fmt.Sprintf("%d", newMaxHR),
			"rider_weight_kg": fmt.Sprintf("%f", newWeight),
		}
		if v, ok := data["workout_name"]; ok {
			settingsMap["workout_name"] = fmt.Sprint(v)
		}
		if err := s.DB.SaveSettings(settingsMap); err != nil {
			log.Printf("failed to persist settings to db: %v", err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]any{
				"ok":     false,
				"errors": []string{fmt.Sprintf("failed to persist settings: %v", err)},
			})
			return
		}
	}

	if v, ok := data["workout_name"]; ok {
		s.State.SetWorkoutName(fmt.Sprint(v))
	}
	s.State.ApplySettings(newPl, newCirc, newMaxHR, newWeight)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"ok":true}`)
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	if s.DB == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]db.RideSummary{})
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	rides, err := s.DB.ListRides(limit, offset)
	if err != nil {
		writeJSONError(w, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rides)
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func derefFloat(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func rideDetailToFIT(detail *db.RideDetail) fit.ActivityData {
	fitPts := make([]fit.Trackpoint, 0, len(detail.Trackpoints))
	for _, p := range detail.Trackpoints {
		fitPts = append(fitPts, fit.Trackpoint{
			Time:      p.Time,
			HR:        p.HR,
			Cadence:   p.Cadence,
			SpeedMps:  p.SpeedMps,
			DistanceM: p.DistM,
			Watts:     p.Watts,
		})
	}
	return fit.ActivityData{
		StartTime:   detail.StartedAt,
		EndTime:     detail.EndedAt,
		ElapsedSec:  detail.DurationSec,
		DistanceM:   detail.DistanceM,
		Calories:    detail.Calories,
		AvgHR:       derefInt(detail.AvgHR),
		MaxHR:       derefInt(detail.MaxHR),
		AvgCadence:  derefInt(detail.AvgCadence),
		MaxCadence:  derefInt(detail.MaxCadence),
		AvgSpeedMps: derefFloat(detail.AvgSpeedMPH) * 0.44704,
		MaxSpeedMps: derefFloat(detail.MaxSpeedMPH) * 0.44704,
		AvgWatts:    derefInt(detail.AvgWatts),
		MaxWatts:    derefInt(detail.MaxWatts),
		Trackpoints: fitPts,
	}
}

func rideDetailToTCX(detail *db.RideDetail) session.TCXData {
	return session.TCXData{
		StartTime:    detail.StartedAt,
		TotalTimeSec: detail.DurationSec,
		TotalDistM:   detail.DistanceM,
		MaxSpeedMps:  derefFloat(detail.MaxSpeedMPH) * 0.44704,
		Calories:     detail.Calories,
		AvgHR:        derefInt(detail.AvgHR),
		MaxHR:        derefInt(detail.MaxHR),
		AvgCadence:   derefInt(detail.AvgCadence),
		AvgWatts:     derefInt(detail.AvgWatts),
		Trackpoints:  detail.Trackpoints,
	}
}

func (s *Server) handleHistorySubroutes(w http.ResponseWriter, r *http.Request) {
	if s.DB == nil {
		http.NotFound(w, r)
		return
	}
	// /api/history/{id}[/export.tcx | /export.fit]
	path := strings.TrimPrefix(r.URL.Path, "/api/history/")
	parts := strings.Split(path, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}

	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, "invalid ride id", http.StatusBadRequest)
		return
	}

	if r.Method == http.MethodDelete {
		if !s.checkAuth(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := s.DB.DeleteRide(id); err != nil {
			writeJSONError(w, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
		return
	}

	detail, err := s.DB.GetRide(id)
	if err != nil || detail == nil {
		http.NotFound(w, r)
		return
	}

	if len(parts) > 1 && parts[1] != "" {
		ts := detail.StartedAt.Format("20060102_150405")
		switch parts[1] {
		case "export.fit":
			data, err := fit.EncodeActivity(rideDetailToFIT(detail))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.ant.fit")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"spin_ride_%s.fit\"", ts))
			w.Write(data)
			return
		case "export.tcx":
			tcx := session.FormatTCX(rideDetailToTCX(detail))
			w.Header().Set("Content-Type", "application/vnd.garmin.tcx+xml")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"spin_ride_%s.tcx\"", ts))
			fmt.Fprint(w, tcx)
			return
		default:
			http.NotFound(w, r)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(detail)
}

func (s *Server) handleWorkouts(w http.ResponseWriter, r *http.Request) {
	builtinList := workout.GetBuiltinWorkouts()
	var all []*workout.Workout
	all = append(all, builtinList...)
	if s.DB != nil {
		if saved, err := s.DB.ListWorkouts(); err == nil {
			all = append(all, saved...)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(all)
}

const maxWorkoutUploadSize = 10 * 1024 * 1024 // 10MB limit

func (s *Server) handleWorkoutImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxWorkoutUploadSize)

	var data []byte
	filename := "workout.json"

	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(maxWorkoutUploadSize); err != nil {
			writeJSONError(w, fmt.Sprintf("upload too large or invalid multipart form: %v", err))
			return
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			writeJSONError(w, fmt.Sprintf("failed to read file: %v", err))
			return
		}
		defer file.Close()
		filename = header.Filename
		data, err = io.ReadAll(io.LimitReader(file, maxWorkoutUploadSize))
		if err != nil {
			writeJSONError(w, fmt.Sprintf("failed to read file data: %v", err))
			return
		}
	} else {
		var err error
		data, err = io.ReadAll(r.Body)
		if err != nil {
			writeJSONError(w, fmt.Sprintf("failed to read request body: %v", err))
			return
		}
		if name := r.URL.Query().Get("filename"); name != "" {
			filename = name
		}
	}

	wo, err := workout.DetectAndParse(filename, data)
	if err != nil {
		writeJSONError(w, fmt.Sprintf("workout parse error: %v", err))
		return
	}

	if wo.ID == "" {
		wo.ID = fmt.Sprintf("custom_%d", time.Now().UnixNano())
	}

	if s.DB != nil {
		if err := s.DB.SaveWorkout(wo); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]any{
				"ok":    false,
				"error": fmt.Sprintf("failed to save workout to database: %v", err),
			})
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"workout": wo,
	})
}

func (s *Server) handleWorkoutSubroutes(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/workouts/")
	if id == "" {
		http.NotFound(w, r)
		return
	}

	for _, bw := range workout.GetBuiltinWorkouts() {
		if bw.ID == id {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(bw)
			return
		}
	}

	if s.DB != nil {
		if wo, err := s.DB.GetWorkout(id); err == nil && wo != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(wo)
			return
		}
	}

	http.NotFound(w, r)
}

func (s *Server) handleSensorsStatus(w http.ResponseWriter, r *http.Request) {
	snap := s.State.GetSnapshot()
	storageOK := false
	if s.DB != nil && s.DB.CheckWritable() == nil {
		storageOK = true
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":           true,
		"sensors":      snap.Sensors,
		"power_source": snap.PowerSource,
		"status":       snap.Status,
		"lan_secured":  s.LANPIN != "",
		"storage_ok":   storageOK,
	})
}

func writeJSONError(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg})
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case string:
		var f float64
		if _, err := fmt.Sscanf(x, "%g", &f); err == nil {
			return f, true
		}
	}
	return 0, false
}

func toInt(v any) (int, bool) {
	if f, ok := toFloat(v); ok {
		return int(f), true
	}
	return 0, false
}

func (s *Server) handleYouTubeTitle(w http.ResponseWriter, r *http.Request) {
	vidID := strings.TrimSpace(r.URL.Query().Get("id"))
	if vidID == "" {
		http.Error(w, "missing video id", http.StatusBadRequest)
		return
	}

	titleCacheMu.RLock()
	cached, ok := titleCache[vidID]
	titleCacheMu.RUnlock()
	if ok {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"title": cached})
		return
	}

	watchURL := "https://www.youtube.com/watch?v=" + url.QueryEscape(vidID)
	oembedURL := "https://www.youtube.com/oembed?url=" + url.QueryEscape(watchURL) + "&format=json"
	resp, err := httpClient.Get(oembedURL)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"title": ""})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"title": ""})
		return
	}

	var payload struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err == nil && payload.Title != "" {
		titleCacheMu.Lock()
		if len(titleCache) > 500 {
			titleCache = make(map[string]string)
		}
		titleCache[vidID] = payload.Title
		titleCacheMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"title": payload.Title})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"title": ""})
}

// Listen binds the listener; on WSAEADDRINUSE-style errors it returns the error.
func Listen(host string, port int) (net.Listener, error) {
	return net.Listen("tcp", net.JoinHostPort(host, fmt.Sprintf("%d", port)))
}
