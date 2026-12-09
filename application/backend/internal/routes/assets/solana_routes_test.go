package assets

// The route must pass the mint's program to admission unchanged, or no deposit is ever found under the key.

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
)

const usdcDevnet = "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"

func newSolanaHarness(t *testing.T, program assets.SolanaTokenProgram) *harness {
	t.Helper()
	standard := models.AssetStandardSolanaSPL
	if program == assets.SolanaToken2022Program {
		standard = models.AssetStandardSolanaToken2022
	}
	return mountHarness(t, solanaFamily, &fakeDescriber{description: tokenmeta.Description{
		Standard: standard, Contract: usdcDevnet, TokenProgram: string(program),
		Name: "USD Coin", Symbol: "USDC", Decimals: 6,
	}}, true)
}

func (h *harness) solanaAdmitBody() string {
	return fmt.Sprintf(`{"contract":%q,"coin":%q,"decimals":6,"reason":"merchant requested USDC"}`,
		usdcDevnet, h.coin)
}

func TestAdmitCarriesTheTokenProgramIntoTheIdentity(t *testing.T) {
	h := newSolanaHarness(t, assets.SolanaOriginalTokenProgram)
	wantKey := "solana:" + string(assets.SolanaOriginalTokenProgram) + ":" + usdcDevnet
	wantID := provisioning.DeriveCanonicalAssetID(h.networkID, wantKey).String()

	status, body := h.do(t, http.MethodGet, h.describePath(usdcDevnet), "")
	if status != http.StatusOK || body["asset_id"] != wantID || body["standard"] != "solana_spl" {
		t.Fatalf("describe = %d %v, want 200 with chain_asset_id %s", status, body, wantID)
	}

	status, body = h.do(t, http.MethodPost, h.admitPath(), h.solanaAdmitBody())
	if status != http.StatusAccepted || body["asset_id"] != wantID {
		t.Fatalf("admit = %d %v, want 202 with chain_asset_id %s", status, body, wantID)
	}
	var stored struct {
		AssetKey string `gorm:"column:asset_key"`
		Standard string `gorm:"column:standard"`
		Program  string `gorm:"column:program"`
		Mint     string `gorm:"column:mint"`
	}
	result := h.db.Raw(`
		SELECT asset_key, standard, identity->>'token_program_id' AS program, identity->>'mint' AS mint
		  FROM chain_assets WHERE id = ?`, wantID).Scan(&stored)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("load the admitted asset: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	if stored.AssetKey != wantKey || stored.Standard != "solana_spl" ||
		stored.Program != string(assets.SolanaOriginalTokenProgram) || stored.Mint != usdcDevnet {
		t.Fatalf("admitted identity = %+v, want key %s under the SPL Token program", stored, wantKey)
	}
}

func TestAToken2022MintIsRefusedByNameOnBothRoutes(t *testing.T) {
	h := newSolanaHarness(t, assets.SolanaToken2022Program)
	revisionsBefore, assetsBefore := h.revisionCount(t), h.assetCount(t)

	for _, request := range []struct{ method, path, body string }{
		{http.MethodGet, h.describePath(usdcDevnet), ""},
		{http.MethodPost, h.admitPath(), h.solanaAdmitBody()},
	} {
		status, body := h.do(t, request.method, request.path, request.body)
		message := errorMessage(body)
		if status != http.StatusConflict || errorCode(body) != "unsupported_standard" ||
			!strings.Contains(message, "solana_token_2022") {
			t.Fatalf("%s %s = %d %v, want 409 unsupported_standard naming solana_token_2022",
				request.method, request.path, status, body)
		}
	}
	if revisions, states := h.revisionCount(t), h.assetCount(t); revisions != revisionsBefore || states != assetsBefore {
		t.Fatalf("a refused Token-2022 mint wrote: revisions %d -> %d, asset states %d -> %d",
			revisionsBefore, revisions, assetsBefore, states)
	}
}
