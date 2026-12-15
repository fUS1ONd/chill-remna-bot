package web

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// GiftPreviewDTO — ответ публичного предпросмотра подарка. Наружу отдаются
// только состояние и срок активации: ни кода, ни получателя, ни номера.
type GiftPreviewDTO struct {
	State    string `json:"state,omitempty"`
	Deadline string `json:"deadline,omitempty"`
	// Invite — код принадлежит обычному приглашению, а не подарку.
	Invite bool `json:"invite,omitempty"`
	// Outcome/Until заполняются только для авторизованного победителя:
	// already_owned и дата его подписки. Чужим не раскрываются.
	Outcome string `json:"outcome,omitempty"`
	Until   string `json:"until,omitempty"`
}

// GiftActivateDTO — ответ активации подарка из веб-кабинета.
type GiftActivateDTO struct {
	State string `json:"state,omitempty"`
	// Outcome — исход общей операции активации (GiftOutcome*/GiftCheck* или
	// состояние подарка). По нему кабинет выбирает экран результата.
	Outcome  string `json:"outcome,omitempty"`
	Deadline string `json:"deadline,omitempty"`
	// Until — дата окончания подарочной подписки по Москве, как Deadline.
	Until string `json:"until,omitempty"`
	// Verified — почта аккаунта подтверждена (условие веб-активации).
	Verified bool   `json:"verified,omitempty"`
	Error    string `json:"error,omitempty"`
}

// handleCabinetGift отдаёт состояние подарка по ?inv=<код>. Ручка публичная:
// страницу открывают до входа. Если передан действующий пропуск, победитель
// получает свой исход already_owned и дату подписки; остальные — только
// публичное состояние. Код не логируется.
func (s *Server) handleCabinetGift(w http.ResponseWriter, r *http.Request) {
	if !s.cabinetOK() {
		http.NotFound(w, r)
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("inv"))
	w.Header().Set("Cache-Control", "no-store")
	if len(code) > 64 {
		writeJSON(w, http.StatusOK, GiftPreviewDTO{State: "invalid"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if id, _, ok := s.miniAuth(r); ok {
		writeJSON(w, http.StatusOK, s.mini.GiftPreviewFor(ctx, id, code))
		return
	}
	writeJSON(w, http.StatusOK, s.mini.GiftPreview(ctx, code))
}

// handleCabinetGiftActivate — авторизованная попытка активировать подарок в
// веб-кабинете. Сервер сам проверяет сессию, подтверждённую почту и состояние
// подарка; неподтверждённая почта получает отказ и не расходует подарок.
func (s *Server) handleCabinetGiftActivate(w http.ResponseWriter, r *http.Request) {
	id, web, ok := s.miniGuard(w, r)
	if !ok {
		return
	}
	if !web {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "только для веб-кабинета"})
		return
	}
	var req struct {
		Code string `json:"code"`
		Inv  string `json:"inv"`
	}
	if !cabinetJSON(r, &req) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	code := strings.TrimSpace(req.Code)
	if code == "" {
		code = strings.TrimSpace(req.Inv)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	dto := s.mini.CabinetGiftActivate(ctx, id, code)
	w.Header().Set("Cache-Control", "no-store")
	if dto.Error != "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": dto.Error})
		return
	}
	writeJSON(w, http.StatusOK, dto)
}
