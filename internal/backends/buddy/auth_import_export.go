package buddy

import (
	"io"
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/backends/buddy/account"
	"github.com/many-mouth/many-mouth/internal/core/adminapi"
)

// maxImportBytes 是一次导入请求体的上限。
const maxImportBytes = 4 << 20

// handleAuthImport 导入凭据（JSON）：以上游返回的账号为准落库，单条失败不影响其它条目。
// 响应只返回账号元信息，不回显任何令牌。
func (p *Provider) handleAuthImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		adminapi.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxImportBytes))
	if err != nil {
		adminapi.WriteError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	items, err := account.ParseImportPayload(raw)
	if err != nil {
		adminapi.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	results, err := p.auth.Import(r.Context(), items)
	if err != nil {
		adminapi.WriteError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	imported, failed := 0, 0
	importedIDs := make([]string, 0, len(results))
	for _, res := range results {
		if res.OK {
			imported++
			importedIDs = append(importedIDs, res.ID)
			continue
		}
		failed++
	}
	if poolID := strings.TrimSpace(r.URL.Query().Get("pool_id")); poolID != "" && p.poolExists(r.Context(), poolID) {
		for _, id := range importedIDs {
			_ = p.accounts.SetPool(r.Context(), id, poolID)
		}
	}
	// 导入完成后异步刷新一次积分，新增账号在首次同步时建立快照。
	p.scheduleImportedAccountsCredits(importedIDs)
	adminapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok": failed == 0, "imported": imported, "failed": failed, "items": results,
	})
}
