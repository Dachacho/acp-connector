package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Dachacho/acp-connector/internal/mobile"
	"github.com/Dachacho/acp-connector/internal/store"
)

const (
	mobilePairExchangePath = "/api/mobile/pair/exchange"
	pairingTTL             = 5 * time.Minute

	mobileExchangeMaxFailures = 10
	mobileExchangeFailWindow  = time.Minute
)

// mobileNow is the clock used by mobile pairing and rate limiting. Tests swap
// it to advance time deterministically.
var mobileNow = time.Now

type pairingCode struct {
	code      string
	expiresAt time.Time
}

type pairingResponse struct {
	Code      string `json:"code"`
	PairURL   string `json:"pairUrl"`
	QRSVG     string `json:"qrSvg"`
	ExpiresAt int64  `json:"expiresAt"`
}

type mobileStatusResponse struct {
	mobile.Status
	Pairing *pairingResponse `json:"pairing"`
}

// EnableMobile switches mobile access to mode and rotates the pairing code on
// success. It is exported so cmd/server can apply --mobile at startup.
func (s *Server) EnableMobile(ctx context.Context, mode string) (mobile.Status, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case mobile.ModeOff, mobile.ModeTailscale, mobile.ModeLAN:
	default:
		return mobile.Status{Mode: mobile.ModeOff}, fmt.Errorf("unknown mobile mode %q", mode)
	}
	if s.mobile == nil {
		return mobile.Status{Mode: mobile.ModeOff}, fmt.Errorf("mobile manager unavailable")
	}
	st, err := s.mobile.Enable(ctx, mode)
	if err != nil {
		return st, err
	}
	if !st.Enabled {
		s.clearPairingCodes()
		return st, nil
	}
	if _, err := s.rotatePairingCode(st.URL); err != nil {
		return st, err
	}
	return st, nil
}

func (s *Server) handleMobileStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	resp := mobileStatusResponse{Status: mobile.Status{Mode: mobile.ModeOff}}
	if s.mobile != nil {
		resp.Status = s.mobile.Status(r.Context())
	}
	if resp.Enabled {
		pairing, err := s.ensurePairingCode(resp.URL)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp.Pairing = pairing
	} else {
		resp.Pairing = nil
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleMobileEnable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		Mode string `json:"mode"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != mobile.ModeTailscale && mode != mobile.ModeLAN {
		writeError(w, http.StatusBadRequest, `mode must be "tailscale" or "lan"`)
		return
	}
	if s.isClosed() {
		writeError(w, http.StatusServiceUnavailable, "server is shutting down")
		return
	}
	st, err := s.EnableMobile(r.Context(), mode)
	if err != nil {
		if st.Error == "" {
			st.Error = err.Error()
		}
		writeJSON(w, http.StatusUnprocessableEntity, mobileStatusResponse{
			Status:  st,
			Pairing: nil,
		})
		return
	}
	s.persistMobileMode(mode)
	resp := mobileStatusResponse{Status: st}
	if st.Enabled {
		pairing, perr := s.ensurePairingCode(st.URL)
		if perr != nil {
			writeError(w, http.StatusInternalServerError, perr.Error())
			return
		}
		resp.Pairing = pairing
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleMobileDisable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	st := mobile.Status{Mode: mobile.ModeOff}
	if s.mobile != nil {
		st = s.mobile.Disable()
	}
	s.clearPairingCodes()
	s.persistMobileMode(mobile.ModeOff)
	writeJSON(w, http.StatusOK, mobileStatusResponse{Status: st, Pairing: nil})
}

// SavedMobileMode returns the user's persisted mobile mode ("tailscale" or
// "lan"), or "" when none is saved, it is "off", invalid, or there is no store.
func (s *Server) SavedMobileMode() string {
	if s.store == nil {
		return ""
	}
	value, ok, err := s.store.GetPref(store.PrefMobileMode)
	if err != nil {
		s.logf("mobile: load mode: %v", err)
		return ""
	}
	if !ok {
		return ""
	}
	switch mode := strings.ToLower(strings.TrimSpace(value)); mode {
	case mobile.ModeTailscale, mobile.ModeLAN:
		return mode
	default:
		return ""
	}
}

func (s *Server) persistMobileMode(mode string) {
	if s.store == nil {
		return
	}
	if err := s.store.SetPref(store.PrefMobileMode, mode); err != nil {
		s.logf("mobile: persist mode: %v", err)
	}
}

func (s *Server) handleMobilePair(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.mobile == nil || !s.mobile.Enabled() {
		writeError(w, http.StatusConflict, "mobile access is disabled")
		return
	}
	st := s.mobile.Status(r.Context())
	if !st.Enabled {
		writeError(w, http.StatusConflict, "mobile access is disabled")
		return
	}
	pairing, err := s.rotatePairingCode(st.URL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, pairing)
}

func (s *Server) handleMobilePairExchange(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.exchangeRateLimited(mobileNow()) {
		writeError(w, http.StatusTooManyRequests, "too many failed pairing attempts; try again later")
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.mobile == nil || !s.mobile.Enabled() {
		s.recordExchangeFailure(mobileNow())
		writeError(w, http.StatusUnauthorized, "invalid or expired pairing code")
		return
	}
	if !s.consumePairingCode(strings.TrimSpace(req.Code)) {
		s.recordExchangeFailure(mobileNow())
		writeError(w, http.StatusUnauthorized, "invalid or expired pairing code")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": s.effectiveMobileToken()})
}

func (s *Server) exchangeRateLimited(now time.Time) bool {
	s.pairingMu.Lock()
	defer s.pairingMu.Unlock()
	if s.mobileExchangeFailures == 0 {
		return false
	}
	if now.Sub(s.mobileExchangeWindowStart) >= mobileExchangeFailWindow {
		s.mobileExchangeFailures = 0
		s.mobileExchangeWindowStart = time.Time{}
		return false
	}
	return s.mobileExchangeFailures >= mobileExchangeMaxFailures
}

func (s *Server) recordExchangeFailure(now time.Time) {
	s.pairingMu.Lock()
	defer s.pairingMu.Unlock()
	if s.mobileExchangeFailures == 0 || now.Sub(s.mobileExchangeWindowStart) >= mobileExchangeFailWindow {
		s.mobileExchangeWindowStart = now
		s.mobileExchangeFailures = 0
	}
	s.mobileExchangeFailures++
}

// handleMobileTokenRotate signs out every paired phone: it issues a fresh
// mobile token (never returned; phones re-pair with a new code), voids
// outstanding pairing codes and ends streams opened with the old token. Only
// the desktop itself (a direct loopback request) may do this, so a leaked
// token can neither rotate nor learn the replacement.
func (s *Server) handleMobileTokenRotate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.directLoopbackRequest(r) {
		writeError(w, http.StatusForbidden, "signing out devices is only allowed from this computer")
		return
	}
	if s.token != "" {
		writeError(w, http.StatusConflict, "a fixed --token is configured; change it to sign out devices")
		return
	}
	if err := s.rotateMobileToken(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.clearPairingCodes()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) rotateMobileToken() error {
	token := newMobileToken()
	if s.store != nil {
		if err := s.store.SetPref(store.PrefMobileToken, token); err != nil {
			return fmt.Errorf("persist mobile token: %w", err)
		}
	}
	s.mobileTokenMu.Lock()
	s.mobileToken = token
	revoked := s.mobileRevoked
	s.mobileRevoked = nil
	s.mobileTokenMu.Unlock()
	if revoked != nil {
		close(revoked)
	}
	return nil
}

// mobileRevokedCh returns a channel closed at the next token rotation.
func (s *Server) mobileRevokedCh() <-chan struct{} {
	s.mobileTokenMu.Lock()
	defer s.mobileTokenMu.Unlock()
	if s.mobileRevoked == nil {
		s.mobileRevoked = make(chan struct{})
	}
	return s.mobileRevoked
}

// mobileTokenRequest reports whether r was authenticated by the mobile token
// (rather than loopback, Tailscale identity or a fixed --token).
func (s *Server) mobileTokenRequest(r *http.Request) bool {
	return s.token == "" && s.mobile != nil && s.mobile.Enabled() &&
		!s.directLoopbackRequest(r) && !s.tailscaleUserRequest(r)
}

func (s *Server) effectiveMobileToken() string {
	if s.token != "" {
		return s.token
	}
	s.mobileTokenMu.Lock()
	defer s.mobileTokenMu.Unlock()
	if s.mobileToken != "" {
		return s.mobileToken
	}
	if s.store != nil {
		saved, ok, err := s.store.GetPref(store.PrefMobileToken)
		if err != nil {
			s.logf("mobile: load token: %v", err)
		} else if token := strings.TrimSpace(saved); ok && token != "" {
			s.mobileToken = token
			return token
		}
	}
	token := newMobileToken()
	if s.store != nil {
		if err := s.store.SetPref(store.PrefMobileToken, token); err != nil {
			s.logf("mobile: persist token: %v", err)
		}
	}
	s.mobileToken = token
	return token
}

func newMobileToken() string {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("httpapi: crypto/rand unavailable: " + err.Error())
	}
	return fmt.Sprintf("%x", raw)
}

func newPairingCodeValue() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate pairing code: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func (s *Server) logf(format string, args ...any) {
	if s.logger != nil {
		s.logger.Printf(format, args...)
	}
}

func (s *Server) prunePairingCodesLocked(now time.Time) {
	kept := s.pairingCodes[:0]
	for _, entry := range s.pairingCodes {
		if entry.expiresAt.After(now) {
			kept = append(kept, entry)
		}
	}
	s.pairingCodes = kept
}

func (s *Server) ensurePairingCode(baseURL string) (*pairingResponse, error) {
	now := mobileNow()
	s.pairingMu.Lock()
	s.prunePairingCodesLocked(now)
	if len(s.pairingCodes) == 0 {
		code, err := newPairingCodeValue()
		if err != nil {
			s.pairingMu.Unlock()
			return nil, err
		}
		s.pairingCodes = append(s.pairingCodes, pairingCode{
			code:      code,
			expiresAt: now.Add(pairingTTL),
		})
	}
	entry := s.pairingCodes[len(s.pairingCodes)-1]
	s.pairingMu.Unlock()
	resp := s.buildPairingResponse(entry, baseURL)
	return &resp, nil
}

func (s *Server) rotatePairingCode(baseURL string) (*pairingResponse, error) {
	now := mobileNow()
	code, err := newPairingCodeValue()
	if err != nil {
		return nil, err
	}
	entry := pairingCode{code: code, expiresAt: now.Add(pairingTTL)}

	s.pairingMu.Lock()
	// Rotation replaces all outstanding codes: only the newest code is valid.
	s.pairingCodes = []pairingCode{entry}
	s.pairingMu.Unlock()

	resp := s.buildPairingResponse(entry, baseURL)
	return &resp, nil
}

func (s *Server) consumePairingCode(code string) bool {
	if code == "" {
		return false
	}
	now := mobileNow()
	s.pairingMu.Lock()
	defer s.pairingMu.Unlock()
	s.prunePairingCodesLocked(now)
	matched := -1
	for i, entry := range s.pairingCodes {
		if subtle.ConstantTimeCompare([]byte(code), []byte(entry.code)) == 1 {
			matched = i
		}
	}
	if matched < 0 {
		return false
	}
	s.pairingCodes = append(s.pairingCodes[:matched], s.pairingCodes[matched+1:]...)
	return true
}

func (s *Server) clearPairingCodes() {
	s.pairingMu.Lock()
	s.pairingCodes = nil
	s.pairingMu.Unlock()
}

func (s *Server) buildPairingResponse(entry pairingCode, baseURL string) pairingResponse {
	pairURL := strings.TrimRight(baseURL, "/") + "/#pair=" + entry.code
	qrSVG, err := mobile.EncodeQRSVG(pairURL)
	if err != nil {
		s.logf("mobile: encode pairing QR: %v", err)
	}
	return pairingResponse{
		Code:      entry.code,
		PairURL:   pairURL,
		QRSVG:     qrSVG,
		ExpiresAt: entry.expiresAt.UnixMilli(),
	}
}
