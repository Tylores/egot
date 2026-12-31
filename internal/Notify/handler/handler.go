package handler

import (
	"encoding/gob"
	"encoding/xml"
	"fmt"
	"net/http"
	"strconv"

	"github.com/Tylores/egot/internal/egotserver/identity"
	"github.com/Tylores/egot/internal/store"
	"github.com/Tylores/egot/sep"
)

func init() {
	gob.Register(&sep.Notification{})
}

type Handler struct {
	repo *store.Store
}

func NewHandler(repo *store.Store) *Handler {
	return &Handler{repo: repo}
}

// NotificationList resource handlers

func (h *Handler) GETNotificationList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	entries := h.repo.GetByOwnerAndPrefix(fmt.Sprintf("%d", sfdi), "ntfy:")
	notifications := make([]*sep.Notification, 0, len(entries))
	for _, entry := range entries {
		if n, ok := entry.Value.(*sep.Notification); ok {
			notifications = append(notifications, n)
		}
	}

	list := &sep.NotificationList{
		List: &sep.List{
			Resource:    &sep.Resource{HrefAttr: "/ntfy"},
			AllAttr:     uint32(len(notifications)),
			ResultsAttr: uint32(len(notifications)),
		},
		Notification: notifications,
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	_ = sep.WriteXML(w, list)
}

func (h *Handler) HEADNotificationList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTNotificationList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTNotificationList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	var ntfy sep.Notification
	_ = xml.NewDecoder(req.Body).Decode(&ntfy)
	owner := fmt.Sprintf("%d", sfdi)
	existing := h.repo.GetByOwnerAndPrefix(owner, "ntfy:")
	id := strconv.Itoa(len(existing) + 1)

	if err := h.repo.SetWithOwner(fmt.Sprintf("ntfy:%d:%s", sfdi, id), &ntfy, owner); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.Header().Set("Location", "/ntfy/"+id)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) DELETENotificationList(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// Notification resource handlers

func (h *Handler) GETNotification(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
	sep.WriteXML(w, &sep.Notification{})
}

func (h *Handler) HEADNotification(w http.ResponseWriter, req *http.Request) {
	if _, err := strconv.Atoi(req.PathValue("id1")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PUTNotification(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) POSTNotification(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func (h *Handler) DELETENotification(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", sep.ContentType)
	w.WriteHeader(http.StatusMethodNotAllowed)
}
