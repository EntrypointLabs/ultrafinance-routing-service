// Holds the two reads other UltraFinance services make with their own service tokens: what agents have counted against
// their daily limits today, and what an app's customers copied over the last days. API keys and user tokens are refused.

package httpapi

import (
	"net/http"
	"strconv"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/keyauth"
)

// These are the most agents one agent spend read may name, and the default and longest window of a copied volume read in days.
const (
	maxSpendAgents    = 200
	defaultVolumeDays = 30
	maxVolumeDays     = 90
)

// AgentSpend is what one agent's orders have counted against its daily limit today, in USD.
type AgentSpend struct {
	AgentID  string `json:"agent_id"`
	SpentUSD string `json:"spent_usd"`
}

// AgentSpendResponse lists what the named agents have counted on the current UTC day; agents with nothing counted are left out.
type AgentSpendResponse struct {
	Day   string       `json:"day"`
	Items []AgentSpend `json:"items"`
}

// CopyVolumeResponse is what an app's customers copied over the last days: the USD and number of placed orders and the number skipped.
type CopyVolumeResponse struct {
	Days            int    `json:"days"`
	CopiedVolumeUSD string `json:"copied_volume_usd"`
	CopiedOrders    int    `json:"copied_orders"`
	SkippedOrders   int    `json:"skipped_orders"`
}

// requireService lets a request through only when its caller signed in with a service token.
func requireService(c *gin.Context) {
	caller, ok := keyauth.CallerFrom(c)
	if !ok || caller.Claims == nil || caller.Claims.Kind != auth.Service {
		httperror.Write(c, httperror.Forbidden("forbidden"))
		return
	}
	c.Next()
}

// agentSpend returns what each agent named in agent_id has counted against its daily limit on the current UTC day.
func (a *API) agentSpend(c *gin.Context) {
	ids := c.QueryArray("agent_id")
	if len(ids) > maxSpendAgents {
		a.respond(c, nil, httperror.BadRequest("at most "+strconv.Itoa(maxSpendAgents)+" agent_id values may be sent"))
		return
	}
	for i, id := range ids {
		parsed, err := uuid.Parse(id)
		if err != nil {
			a.respond(c, nil, httperror.BadRequest("agent_id must be a UUID"))
			return
		}
		ids[i] = parsed.String()
	}
	if a.cfg.Spending == nil {
		a.respond(c, nil, httperror.New(http.StatusServiceUnavailable, CodeNotConfigured, "agent spending cannot be read right now"))
		return
	}
	day, spent, err := a.cfg.Spending.SpentToday(c.Request.Context(), ids)
	if err != nil {
		a.respond(c, nil, err)
		return
	}
	out := AgentSpendResponse{Day: day, Items: make([]AgentSpend, 0, len(spent))}
	for _, id := range ids {
		if amount, ok := spent[id]; ok {
			out.Items = append(out.Items, AgentSpend{AgentID: id, SpentUSD: amount})
			delete(spent, id)
		}
	}
	a.respond(c, out, nil)
}

// copyVolume returns what the customers of the app named in app_id copied over the last days.
func (a *API) copyVolume(c *gin.Context) {
	appID, err := strconv.Atoi(c.Query("app_id"))
	if err != nil || appID < 1 {
		a.respond(c, nil, httperror.BadRequest("app_id must be a positive integer"))
		return
	}
	days, err := intQuery(c, "days", defaultVolumeDays, maxVolumeDays)
	if err != nil {
		a.respond(c, nil, err)
		return
	}
	if a.cfg.Copies == nil {
		a.respond(c, nil, httperror.New(http.StatusServiceUnavailable, CodeNotConfigured, "copied orders cannot be read right now"))
		return
	}
	v, err := a.cfg.Copies.Volume(c.Request.Context(), appID, days)
	if err != nil {
		a.respond(c, nil, err)
		return
	}
	a.respond(c, CopyVolumeResponse{Days: days, CopiedVolumeUSD: v.CopiedVolumeUSD, CopiedOrders: v.CopiedOrders, SkippedOrders: v.SkippedOrders}, nil)
}
