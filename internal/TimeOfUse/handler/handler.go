package handler

import (
	"net/http"

	"github.com/Tylores/egot/internal/simclock"
	"github.com/Tylores/egot/sep"
)

type Handler struct {
	clock *simclock.Clock
}

func NewHandler() *Handler {
	return &Handler{clock: simclock.New()}
}

// SetClock attaches a shared simulated clock to the TimeOfUse handler.
func (h *Handler) SetClock(c *simclock.Clock) {
	if c != nil {
		h.clock = c
	}
}

// Time resource handlers

func (h *Handler) GETTime(w http.ResponseWriter, req *http.Request) {
	now := h.clock.Unix()
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, &sep.Time{
		Resource:    &sep.Resource{HrefAttr: "/tm"},
		CurrentTime: sep.TimeType(now),
		LocalTime:   sep.TimeType(now),
		Quality:     7,
	})
}

func (h *Handler) HEADTime(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTTime(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) POSTTime(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETETime(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}
