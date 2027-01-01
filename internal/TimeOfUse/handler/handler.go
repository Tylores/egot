package handler

import (
	"net/http"
	"sync/atomic"

	"github.com/Tylores/egot/internal/simclock"
	"github.com/Tylores/egot/sep"
)

type Handler struct {
	clock atomic.Pointer[simclock.Clock]
}

func NewHandler() *Handler {
	h := &Handler{}
	h.SetClock(simclock.New())
	return h
}

// SetClock attaches a shared simulated clock to the TimeOfUse handler.
func (h *Handler) SetClock(c *simclock.Clock) {
	if c != nil {
		h.clock.Store(c)
	}
}

func (h *Handler) GETTime(w http.ResponseWriter, req *http.Request) {
	_ = sep.WriteXML(w, sep.NewTimeAt(sep.NewResource("/tm"), h.clock.Load().Now()))
}
