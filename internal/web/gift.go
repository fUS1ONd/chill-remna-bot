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
}

// handleCabinetGift отдаёт состояние подарка по ?inv=<код>. Ручка публичная:
// страницу открывают до входа. Код не логируется.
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
	writeJSON(w, http.StatusOK, s.mini.GiftPreview(ctx, code))
}
