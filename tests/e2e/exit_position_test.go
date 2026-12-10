//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"envoytrade/internal/domain"
	"testbroker/sdk"
)

func TestE2E_ExitPosition(t *testing.T) {
	h := NewHarness(t)

	if err := h.AdminSDK.SetExecutionMode("instant"); err != nil {
		t.Fatalf("set execution mode: %v", err)
	}

	t.Run("Follower_DirectExit_SingleProduct_LeavesOtherProductsAndAccountsIntact", func(t *testing.T) {
		mCli1 := h.MasterClient("master01")
		fCliA := h.FollowerClient("follow01a")

		// Ensure clean slate
		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
		time.Sleep(150 * time.Millisecond)

		// Follower opens RELIANCE CNC (10), RELIANCE MIS (5), and NIFTY26OCTFUT NRML (75)
		for _, op := range []sdk.OrderParams{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 10, Product: "CNC"},
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 5, Product: "MIS"},
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", TransactionType: "BUY", OrderType: "MARKET", Quantity: 75, Product: "NRML"},
		} {
			if _, err := fCliA.PlaceOrder("regular", op); err != nil {
				t.Fatalf("follower place %s %s: %v", op.Tradingsymbol, op.Product, err)
			}
		}

		// Master opens RELIANCE MIS (10) so we verify Master is untouched
		if _, err := mCli1.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 10, Product: "MIS",
		}); err != nil {
			t.Fatalf("master place order: %v", err)
		}
		time.Sleep(200 * time.Millisecond)

		// Exit strictly Follower RELIANCE (MIS)
		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/exit", Follow01AID), map[string]any{
			"instrument": "RELIANCE",
			"product":    "MIS",
		})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("exit position failed: status=%d body=%s err=%v", resp.StatusCode, string(body), err)
		}

		var res domain.SquareOffResult
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatalf("unmarshal result: %v", err)
		}
		if res.Action != "position_exit" || res.Status != "completed" || res.PositionsSquaredOff != 1 {
			t.Errorf("unexpected result: %+v", res)
		}

		// Verify Follower RELIANCE MIS == 0, while CNC == 10 and NIFTY == 75
		fPos, err := fCliA.GetPositions()
		if err != nil {
			t.Fatalf("get follower positions: %v", err)
		}
		var misQty, cncQty, niftyQty int
		for _, p := range fPos.Net {
			switch {
			case p.Tradingsymbol == "RELIANCE" && p.Product == "MIS":
				misQty = p.Quantity
			case p.Tradingsymbol == "RELIANCE" && p.Product == "CNC":
				cncQty = p.Quantity
			case p.Tradingsymbol == "NIFTY26OCTFUT" && p.Product == "NRML":
				niftyQty = p.Quantity
			}
		}
		if misQty != 0 {
			t.Errorf("expected follower RELIANCE MIS == 0, got %d", misQty)
		}
		if cncQty != 10 {
			t.Errorf("expected follower RELIANCE CNC == 10, got %d", cncQty)
		}
		if niftyQty != 75 {
			t.Errorf("expected follower NIFTY26OCTFUT NRML == 75, got %d", niftyQty)
		}

		// Verify Master RELIANCE MIS remains open (10)
		mPos, _ := mCli1.GetPositions()
		var masterMis int
		for _, p := range mPos.Net {
			if p.Tradingsymbol == "RELIANCE" && p.Product == "MIS" {
				masterMis = p.Quantity
			}
		}
		if masterMis != 10 {
			t.Errorf("expected master RELIANCE MIS == 10, got %d", masterMis)
		}

		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
	})

	t.Run("Follower_ShortPosition_Exit_PlacesBuyOrder", func(t *testing.T) {
		fCliA := h.FollowerClient("follow01a")
		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01AID), map[string]any{})

		if _, err := fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", TransactionType: "SELL", OrderType: "MARKET", Quantity: 75, Product: "NRML",
		}); err != nil {
			t.Fatalf("place short order: %v", err)
		}

		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/exit", Follow01AID), map[string]any{
			"instrument": "NIFTY26OCTFUT",
			"product":    "NRML",
		})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("exit short position failed: status=%d body=%s err=%v", resp.StatusCode, string(body), err)
		}

		var res domain.SquareOffResult
		_ = json.Unmarshal(body, &res)
		if res.Status != "completed" || len(res.Orders) != 1 || res.Orders[0].Side != "BUY" || res.Orders[0].Quantity != 75 {
			t.Errorf("expected BUY 75 order, got %+v", res)
		}
	})

	t.Run("Follower_Disabled_ManualExit_Allowed", func(t *testing.T) {
		fCliB := h.FollowerClient("follow01b")
		_, _, _ = h.EnvoyAPI(http.MethodPatch, "/api/v1/accounts/"+Follow01BID, map[string]any{"enabled": false})

		if _, err := fCliB.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 25, Product: "CNC",
		}); err != nil {
			t.Fatalf("place disabled follower order: %v", err)
		}

		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/exit", Follow01BID), map[string]any{
			"instrument": "RELIANCE",
			"product":    "CNC",
		})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("expected disabled follower manual exit 200 OK, got status=%d body=%s err=%v", resp.StatusCode, string(body), err)
		}

		bPos, _ := fCliB.GetPositions()
		for _, p := range bPos.Net {
			if p.Tradingsymbol == "RELIANCE" && p.Product == "CNC" && p.Quantity != 0 {
				t.Errorf("expected disabled follower RELIANCE CNC == 0, got %d", p.Quantity)
			}
		}
	})

	t.Run("Master_ExitPosition_CascadesToEnabledFollowers_SkipsDisabled_PreservesOtherSymbols", func(t *testing.T) {
		mCli1 := h.MasterClient("master01")
		fCliA := h.FollowerClient("follow01a")
		fCliB := h.FollowerClient("follow01b")

		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
		_, _, _ = h.EnvoyAPI(http.MethodPatch, "/api/v1/accounts/"+Follow01BID, map[string]any{"enabled": false})
		time.Sleep(150 * time.Millisecond)

		ordersBefore, _ := fCliA.GetOrders()
		prevCount := len(ordersBefore)

		// Master opens RELIANCE (CNC) and NIFTY26OCTFUT (NRML) -> fan-out copies both to follow01a
		if _, err := mCli1.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 10, Product: "CNC",
		}); err != nil {
			t.Fatalf("master place reliance: %v", err)
		}
		if _, err := mCli1.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", TransactionType: "BUY", OrderType: "MARKET", Quantity: 75, Product: "NRML",
		}); err != nil {
			t.Fatalf("master place nifty: %v", err)
		}

		// Disabled follower 01b holds its own RELIANCE CNC position
		if _, err := fCliB.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 10, Product: "CNC",
		}); err != nil {
			t.Fatalf("disabled follower place reliance: %v", err)
		}

		// Wait for follow01a to receive both copy orders
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			cur, err := fCliA.GetOrders()
			if err == nil && len(cur) >= prevCount+2 {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}

		// Exit strictly RELIANCE (CNC) from Master -> cascades to follow01a, skips follow01b, keeps NIFTY open
		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/exit", Master01ID), map[string]any{
			"instrument": "RELIANCE",
			"product":    "CNC",
		})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("master exit position failed: status=%d body=%s err=%v", resp.StatusCode, string(body), err)
		}

		var res domain.SquareOffResult
		_ = json.Unmarshal(body, &res)
		if res.Action != "position_exit" || res.Status != "completed" || res.FollowersAffected != 3 || res.PositionsSquaredOff != 4 {
			t.Errorf("expected 4 positions exited (master + 3 enabled followers), got %+v", res)
		}
		for _, ord := range res.Orders {
			if ord.AccountID.String() == Follow01BID {
				t.Errorf("disabled follower %s should not appear in cascade orders", Follow01BID)
			}
		}

		// Wait briefly for postbacks and verify no flip / double execution
		time.Sleep(400 * time.Millisecond)

		mPos, _ := mCli1.GetPositions()
		fPos, _ := fCliA.GetPositions()
		bPos, _ := fCliB.GetPositions()

		checkQty := func(label string, net []sdk.Position, sym, prod string, want int) {
			var got int
			for _, p := range net {
				if p.Tradingsymbol == sym && p.Product == prod {
					got = p.Quantity
				}
			}
			if got != want {
				t.Errorf("%s %s (%s): got qty %d, want %d", label, sym, prod, got, want)
			}
		}

		checkQty("master01", mPos.Net, "RELIANCE", "CNC", 0)
		checkQty("master01", mPos.Net, "NIFTY26OCTFUT", "NRML", 75)
		checkQty("follow01a", fPos.Net, "RELIANCE", "CNC", 0)
		checkQty("follow01a", fPos.Net, "NIFTY26OCTFUT", "NRML", 75)
		checkQty("follow01b (disabled)", bPos.Net, "RELIANCE", "CNC", 10)

		// Cleanup
		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/exit", Follow01BID), map[string]any{
			"instrument": "RELIANCE", "product": "CNC",
		})
		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
	})

	t.Run("Master_ExitPosition_ModelB_HonorsCloneFactorAndPreservesExtraManualLots", func(t *testing.T) {
		mCli1 := h.MasterClient("master01")
		fCliA := h.FollowerClient("follow01a") // clone_factor = 1.0
		fCliC := h.FollowerClient("follow01c") // clone_factor = 0.7

		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
		time.Sleep(150 * time.Millisecond)

		ordersBefore, _ := fCliA.GetOrders()
		prevCount := len(ordersBefore)

		// Master buys 10 RELIANCE MIS -> follow01a gets 10, follow01c gets 7
		if _, err := mCli1.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 10, Product: "MIS",
		}); err != nil {
			t.Fatalf("master place reliance mis: %v", err)
		}

		// Wait for copy fan-out to follow01a
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			cur, err := fCliA.GetOrders()
			if err == nil && len(cur) > prevCount {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}

		// follow01a manually adds +5 RELIANCE MIS -> total 15
		if _, err := fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 5, Product: "MIS",
		}); err != nil {
			t.Fatalf("follow01a manual buy: %v", err)
		}
		time.Sleep(150 * time.Millisecond)

		// Master exits RELIANCE MIS -> follow01a exits 10 (retains +5 manual), follow01c exits 7 (-> 0)
		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/exit", Master01ID), map[string]any{
			"instrument": "RELIANCE",
			"product":    "MIS",
		})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("master exit position failed: status=%d body=%s err=%v", resp.StatusCode, string(body), err)
		}

		time.Sleep(300 * time.Millisecond)

		getQty := func(cli *sdk.Client, sym, prod string) int {
			pos, _ := cli.GetPositions()
			for _, p := range pos.Net {
				if p.Tradingsymbol == sym && p.Product == prod {
					return p.Quantity
				}
			}
			return 0
		}

		if got := getQty(mCli1, "RELIANCE", "MIS"); got != 0 {
			t.Errorf("expected master01 RELIANCE MIS == 0, got %d", got)
		}
		if got := getQty(fCliA, "RELIANCE", "MIS"); got != 5 {
			t.Errorf("expected follow01a RELIANCE MIS == 5 (manual lots preserved), got %d", got)
		}
		if got := getQty(fCliC, "RELIANCE", "MIS"); got != 0 {
			t.Errorf("expected follow01c (0.7x) RELIANCE MIS == 0, got %d", got)
		}

		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
	})

	t.Run("PendingLimitOrder_CancelledOnlyForMatchingProduct", func(t *testing.T) {
		fCliA := h.FollowerClient("follow01a")
		if _, err := fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 5, Product: "MIS",
		}); err != nil {
			t.Fatalf("place market mis: %v", err)
		}

		if err := h.AdminSDK.SetExecutionMode("manual"); err != nil {
			t.Fatalf("set manual mode: %v", err)
		}
		defer func() { _ = h.AdminSDK.SetExecutionMode("instant") }()

		misLimit, err := fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "LIMIT", Quantity: 5, Price: 2300, Product: "MIS",
		})
		if err != nil {
			t.Fatalf("place mis limit: %v", err)
		}
		cncLimit, err := fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "LIMIT", Quantity: 5, Price: 2300, Product: "CNC",
		})
		if err != nil {
			t.Fatalf("place cnc limit: %v", err)
		}

		// Switch back to instant for market exit execution after pre-cancel check?
		// Keep manual or instant: PlaceOrder still records order; switch instant before exit only if instant fill verification needed
		_ = h.AdminSDK.SetExecutionMode("instant")
		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/exit", Follow01AID), map[string]any{
			"instrument": "RELIANCE",
			"product":    "MIS",
		})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("exit mis failed: status=%d body=%s err=%v", resp.StatusCode, string(body), err)
		}

		orders, _ := fCliA.GetOrders()
		var misStatus, cncStatus string
		for _, o := range orders {
			if o.OrderID == misLimit.OrderID {
				misStatus = o.Status
			}
			if o.OrderID == cncLimit.OrderID {
				cncStatus = o.Status
			}
		}
		if misStatus != "CANCELLED" {
			t.Errorf("expected MIS limit order CANCELLED, got %q", misStatus)
		}
		if cncStatus != "OPEN" {
			t.Errorf("expected CNC limit order to remain OPEN, got %q", cncStatus)
		}
		_, _ = fCliA.CancelOrder("regular", cncLimit.OrderID, nil)
		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01AID), map[string]any{})
	})

	t.Run("Validation_NotFound_And_EmptyPosition", func(t *testing.T) {
		// 1. Stale/empty position -> 200 OK with status=empty
		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/exit", Follow01AID), map[string]any{
			"instrument": "INFY",
			"product":    "CNC",
		})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("empty exit failed: status=%d body=%s err=%v", resp.StatusCode, string(body), err)
		}
		var emptyRes domain.SquareOffResult
		_ = json.Unmarshal(body, &emptyRes)
		if emptyRes.Status != "empty" || emptyRes.PositionsSquaredOff != 0 {
			t.Errorf("expected status=empty, got %+v", emptyRes)
		}

		// 2. Validation & NotFound
		badUUID := "not-a-uuid"
		missingUUID := "99999999-9999-9999-9999-999999999999"
		for _, tc := range []struct {
			path string
			raw  string
			want int
		}{
			{"/api/v1/accounts/" + badUUID + "/positions/exit", `{"instrument":"RELIANCE","product":"CNC"}`, http.StatusBadRequest},
			{"/api/v1/accounts/" + Follow01AID + "/positions/exit", `{bad-json`, http.StatusBadRequest},
			{"/api/v1/accounts/" + Follow01AID + "/positions/exit", `{"instrument":"","product":"CNC"}`, http.StatusBadRequest},
			{"/api/v1/accounts/" + Follow01AID + "/positions/exit", `{"instrument":"RELIANCE","product":""}`, http.StatusBadRequest},
			{"/api/v1/accounts/" + missingUUID + "/positions/exit", `{"instrument":"RELIANCE","product":"CNC"}`, http.StatusNotFound},
		} {
			var body io.Reader = bytes.NewBufferString(tc.raw)
			req, _ := http.NewRequest(http.MethodPost, h.EnvoyURL+tc.path, body)
			req.Header.Set("Content-Type", "application/json")
			resp, err := h.HTTPClient.Do(req)
			if err != nil {
				t.Fatalf("POST %s failed: %v", tc.path, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("POST %s: expected %d, got %d", tc.path, tc.want, resp.StatusCode)
			}
		}
	})
}
