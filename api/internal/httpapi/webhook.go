package httpapi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
)

type WebhookService interface {
	Receive(ctx context.Context, gateway string, h http.Header, body []byte) error
}

type webhookHandler struct {
	log     *slog.Logger
	service WebhookService
}

// receive passa o corpo como chegou: a assinatura é sobre esses bytes. Só responde
// 200 com o efeito gravado. Com outro status, o gateway tenta de novo.
func (h webhookHandler) receive(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_event", "corpo ilegível")
		return
	}
	if err := h.service.Receive(r.Context(), r.PathValue("gateway"), r.Header, body); err != nil {
		fail(w, r, h.log, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}
