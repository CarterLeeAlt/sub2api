package admin

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

func (h *ChannelHandler) GetPlatformPricing(c *gin.Context) {
	platform := strings.TrimSpace(c.Query("platform"))
	if platform != "openai" {
		response.Error(c, http.StatusBadRequest, "Only OpenAI platform pricing is available")
		return
	}
	view, err := h.channelService.InUseOpenAIPricing(c.Request.Context(), h.accountRepo, h.usageLogRepo, h.compositeResolver)
	if err != nil {
		response.Error(c, http.StatusInternalServerError, err.Error())
		return
	}
	response.Success(c, view)
}

func (h *ChannelHandler) RefreshPlatformPricing(c *gin.Context) {
	platform := strings.TrimSpace(c.Query("platform"))
	if platform != "openai" {
		response.Error(c, http.StatusBadRequest, "Only OpenAI platform pricing is available")
		return
	}
	err := h.pricingService.RefreshPlatformPricing(c.Request.Context(), platform)
	if errors.Is(err, service.ErrOfficialPricingBusy) {
		response.Error(c, http.StatusConflict, err.Error())
		return
	}
	// A failed check still returns the usable catalog and its explicit error status.
	// The page must retain prices and show why the update failed.
	view, viewErr := h.channelService.InUseOpenAIPricing(c.Request.Context(), h.accountRepo, h.usageLogRepo, h.compositeResolver)
	if viewErr != nil {
		response.Error(c, http.StatusInternalServerError, viewErr.Error())
		return
	}
	response.Success(c, view)
}
