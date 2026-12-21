package admin

import (
	"context"

	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
)

// codexDiagnosticProbe 是降智检测需要的最小探测能力：号原生、无用户 Key。
type codexDiagnosticProbe interface {
	service.CodexNativeDiagnosticProbe
}

type codexDiagnosticItem struct {
	Model string `json:"model"`
	service.CodexDiagnosticVerdict
}

func (h *AccountHandler) DiagnoseCodexModels(c *gin.Context) {
	h.diagnoseCodexModels(c)
}

// diagnoseCodexModels 用目标账号自身的上游凭据逐个模型打探测，不再要求用户
// 选择计费 Key，也不再回环进公开网关。
func (h *AccountHandler) diagnoseCodexModels(c *gin.Context) {
	accountID, ok := codexTicketAccountID(c)
	if !ok {
		return
	}
	if h.codexDiagnostic == nil {
		codexTicketError(c, service.ErrCodexTicketUnavailable)
		return
	}
	var input struct {
		Models []string `json:"models"`
	}
	if err := c.ShouldBindJSON(&input); err != nil || len(input.Models) == 0 || len(input.Models) > 32 {
		response.BadRequest(c, "Select up to 32 models")
		return
	}
	bank, err := h.loadCodexDiagnosticBank(c.Request.Context(), false)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	bank, err = h.codexDiagnostic.CodexDiagnosticBankForAccount(c.Request.Context(), accountID, bank)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	modelSet := make(map[string]bool, len(bank.Models))
	for _, model := range bank.Models {
		modelSet[model] = true
	}
	seen := make(map[string]bool, len(input.Models))
	for _, model := range input.Models {
		if !modelSet[model] || seen[model] {
			response.BadRequest(c, "Invalid or duplicate GPT model")
			return
		}
		seen[model] = true
	}
	results := make([]codexDiagnosticItem, 0, len(input.Models))
	for _, model := range input.Models {
		if c.Request.Context().Err() != nil {
			break
		}
		verdict := service.RunCodexDubiasDiagnostic(c.Request.Context(), h.codexDiagnostic, bank, accountID, model, service.CodexDiagnosticRoundTimeout)
		results = append(results, codexDiagnosticItem{Model: model, CodexDiagnosticVerdict: verdict})
	}
	response.Success(c, gin.H{"items": results, "canceled": c.Request.Context().Err() != nil})
}

func (h *AccountHandler) loadCodexDiagnosticBank(ctx context.Context, refresh bool) (*service.CodexDiagnosticBank, error) {
	if h.codexDiagnosticBank != nil {
		return h.codexDiagnosticBank(ctx, refresh)
	}
	return service.LoadCodexDiagnosticBank(ctx, refresh)
}

func (h *AccountHandler) GetCodexDiagnosticFingerprint(c *gin.Context) {
	h.codexDiagnosticFingerprint(c, false)
}
func (h *AccountHandler) RefreshCodexDiagnosticFingerprint(c *gin.Context) {
	h.codexDiagnosticFingerprint(c, true)
}

func (h *AccountHandler) GetCodexDiagnosticModels(c *gin.Context) {
	h.codexDiagnosticAccountModels(c, false)
}
func (h *AccountHandler) RefreshCodexDiagnosticModels(c *gin.Context) {
	h.codexDiagnosticAccountModels(c, true)
}
func (h *AccountHandler) codexDiagnosticAccountModels(c *gin.Context, refresh bool) {
	accountID, ok := codexTicketAccountID(c)
	if !ok {
		return
	}
	if h.codexDiagnostic == nil {
		codexTicketError(c, service.ErrCodexTicketUnavailable)
		return
	}
	bank, err := h.loadCodexDiagnosticBank(c.Request.Context(), refresh)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	bank, err = h.codexDiagnostic.CodexDiagnosticBankForAccount(c.Request.Context(), accountID, bank)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"detector": "dubias", "commit": bank.Version, "models": bank.Models})
}
func (h *AccountHandler) codexDiagnosticFingerprint(c *gin.Context, refresh bool) {
	bank, err := h.loadCodexDiagnosticBank(c.Request.Context(), refresh)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"detector": "dubias", "commit": bank.Version, "models": bank.Models})
}
