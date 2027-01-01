package handler

import (
	"encoding/gob"
	"fmt"
	"net/http"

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
			Resource: &sep.Resource{HrefAttr: "/ntfy"},
		},
		Notification: notifications,
	}

	sep.WriteList(w, req, list, &list.Notification)
}

func (h *Handler) POSTNotificationList(w http.ResponseWriter, req *http.Request) {
	sfdi := identity.From(req).SFDI

	var ntfy sep.Notification
	if err := sep.DecodeXML(req.Body, &ntfy); err != nil || ntfy.SubscriptionBase == nil || ntfy.SubscribedResource == "" || ntfy.SubscriptionURI == "" {
		sep.WriteError(w, http.StatusBadRequest, 0)
		return
	}
	owner := fmt.Sprintf("%d", sfdi)
	id := sep.NewID()

	if err := h.repo.SetWithOwner(fmt.Sprintf("ntfy:%d:%s", sfdi, id), &ntfy, owner); err != nil {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}

	w.Header().Set("Location", "/ntfy/"+id)
	w.WriteHeader(http.StatusCreated)
}

func (h *Handler) GETNotification(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("ntfy:%d:%s", identity.From(req).SFDI, req.PathValue("id1"))
	val, ok := h.repo.Get(key)
	if !ok {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	item, ok := val.(*sep.Notification)
	if !ok {
		sep.WriteError(w, http.StatusInternalServerError, 0)
		return
	}
	_ = sep.WriteXML(w, item)
}

func (h *Handler) DELETENotification(w http.ResponseWriter, req *http.Request) {
	key := fmt.Sprintf("ntfy:%d:%s", identity.From(req).SFDI, req.PathValue("id1"))
	if !h.repo.HasKey(key) {
		sep.WriteError(w, http.StatusNotFound, 0)
		return
	}
	h.repo.Delete(key)
	w.WriteHeader(http.StatusNoContent)
}
