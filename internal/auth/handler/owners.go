package handler

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/huy090202/auth-gate/internal/auth/client"
	"github.com/huy090202/auth-gate/internal/platform/httpx"
	"github.com/huy090202/auth-gate/internal/platform/id"
)

// ownerView is a tenant's counters as the operator sees them.
type ownerView struct {
	TenantID    string `json:"tenantId"`
	ClientCount int    `json:"clientCount"`
	ClientQuota int    `json:"clientQuota"`
	SuspendedAt string `json:"suspendedAt,omitempty"`
}

func viewOwner(o client.Owner) ownerView {
	return ownerView{
		TenantID: o.TenantID, ClientCount: o.ClientCount, ClientQuota: o.ClientQuota, SuspendedAt: rfc3339(o.SuspendedAt),
	}
}

func writeOwner(w http.ResponseWriter, o client.Owner, err error) {
	if err != nil {
		writeServiceError(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, viewOwner(o))
}

// getOwners answers the owners of up to 50 tenants with one batched read, one
// view per id in the order given; a tenant with no owner item has the defaults. An invalid ids list is 400 invalid_id.
func (h *admin) getOwners(w http.ResponseWriter, r *http.Request) {
	owners, err := h.svc.GetOwners(r.Context(), strings.Split(r.URL.Query().Get("ids"), ","))
	if errors.Is(err, client.ErrInvalid) || errors.Is(err, id.ErrInvalid) {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", nil)
		return
	}
	if err != nil {
		writeServiceError(w, err)
		return
	}
	views := make([]ownerView, len(owners))
	for i, o := range owners {
		views[i] = viewOwner(o)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"owners": views})
}

func (h *admin) getOwner(w http.ResponseWriter, r *http.Request) {
	o, err := h.svc.GetOwner(r.Context(), r.PathValue("tenantId"))
	writeOwner(w, o, err)
}

// patchOwner changes the quota, the only field an operator sets on a tenant.
func (h *admin) patchOwner(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientQuota *int `json:"clientQuota"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		writeServiceError(w, err)
		return
	}
	if body.ClientQuota == nil {
		writeServiceError(w, fmt.Errorf("%w: clientQuota is required", client.ErrInvalid))
		return
	}
	o, err := h.svc.SetQuota(r.Context(), r.PathValue("tenantId"), *body.ClientQuota)
	writeOwner(w, o, err)
}

// suspendOwner and unsuspendOwner ignore the request body, so an empty one works.
func (h *admin) suspendOwner(w http.ResponseWriter, r *http.Request) {
	o, err := h.svc.SuspendOwner(r.Context(), r.PathValue("tenantId"))
	writeOwner(w, o, err)
}

func (h *admin) unsuspendOwner(w http.ResponseWriter, r *http.Request) {
	o, err := h.svc.UnsuspendOwner(r.Context(), r.PathValue("tenantId"))
	writeOwner(w, o, err)
}
