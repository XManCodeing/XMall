package http

import (
	"encoding/json"
	"io"
	"net/http"

	c "github.com/XManCodeing/XMall/internal/modules/telegram/recovery/contract"
	"github.com/XManCodeing/XMall/internal/platform/http/response"
	"github.com/gin-gonic/gin"
)

// WithRepairManagement exposes separate exact grants, never a general-purpose task mutation endpoint.
func (h *Handler) WithRepairManagement(port c.RepairManagement) *Handler {
	h.repairs = port
	return h
}

func (h *Handler) registerRepairs(admin gin.IRoutes) {
	if h.repairs == nil {
		return
	}
	const base = "/telegram-bot/recovery/tasks/:id/"
	admin.GET(base+"repair-items", h.listRepairs)
	admin.POST(base+"drain-attestations", h.repair("drain-attestations"))
	admin.POST(base+"archive-support", h.repair("archive-support"))
	admin.POST(base+"waive-panel", h.repair("waive-panel"))
}

func (h *Handler) listRepairs(ctx *gin.Context) {
	actor, ok := h.ready(ctx)
	if !ok {
		return
	}
	id, ok := taskID(ctx)
	if !ok {
		return
	}
	items, err := h.repairs.RepairItems(ctx.Request.Context(), id, actor)
	if err != nil {
		fail(ctx, err)
		return
	}
	if items == nil {
		items = []c.RepairItem{}
	}
	response.Success(ctx, gin.H{"items": items})
}

func (h *Handler) repair(action string) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		actor, ok := h.ready(ctx)
		if !ok {
			return
		}
		id, ok := taskID(ctx)
		if !ok {
			return
		}
		var input c.RepairInput
		decoder := json.NewDecoder(http.MaxBytesReader(ctx.Writer, ctx.Request.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
			fail(ctx, c.ErrInvalid)
			return
		}
		if err := h.repairs.Repair(ctx.Request.Context(), id, actor, action, input); err != nil {
			fail(ctx, err)
			return
		}
		response.Success(ctx, gin.H{"recorded": true})
	}
}
