//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"envoytrade/internal/domain"
	"testbroker/sdk"
)

func TestE2E_SquareOff(t *testing.T) {
	h := NewHarness(t)

	// Ensure execution mode is instant
	if err := h.AdminSDK.SetExecutionMode("instant"); err != nil {
		t.Fatalf("set execution mode: %v", err)
	}

	t.Run("Follower_SquareOff_SingleAccount_AllPositions", func(t *testing.T) {
		// 1. Follower 01A buys 75 NIFTY26OCTFUT
		fCliA := h.FollowerClient("follow01a")
		_, err := fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange:        "NFO",
			Tradingsymbol:   "NIFTY26OCTFUT",
			TransactionType: "BUY",
			OrderType:       "MARKET",
			Quantity:        75,
			Product:         "NRML",
		})
		if err != nil {
			t.Fatalf("follower 01a place buy order: %v", err)
		}

		// Verify follower 01A has positive net position
		pos, err := fCliA.GetPositions()
		if err != nil {
			t.Fatalf("follower 01a get positions: %v", err)
		}
		var foundNifty bool
		for _, p := range pos.Net {
			if p.Tradingsymbol == "NIFTY26OCTFUT" && p.Quantity > 0 {
				foundNifty = true
				break
			}
		}
		if !foundNifty {
			t.Fatalf("expected follower 01a to have open NIFTY26OCTFUT position, got %+v", pos.Net)
		}

		// Also place an order for Master 01 so we can verify Master is NOT touched
		mCli1 := h.MasterClient("master01")
		_, err = mCli1.PlaceOrder("regular", sdk.OrderParams{
			Exchange:        "NSE",
			Tradingsymbol:   "RELIANCE",
			TransactionType: "BUY",
			OrderType:       "MARKET",
			Quantity:        10,
			Product:         "CNC",
		})
		if err != nil {
			t.Fatalf("master 01 place order: %v", err)
		}

		// 2. Call Square-Off for follower 01A
		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01AID), map[string]any{})
		if err != nil {
			t.Fatalf("square-off request failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", resp.StatusCode, string(body))
		}

		var res map[string]any
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if res["status"] != "completed" {
			t.Errorf("expected status 'completed', got %v", res["status"])
		}

		// 3. Verify Follower 01A position is flattened to 0
		posAfter, err := fCliA.GetPositions()
		if err != nil {
			t.Fatalf("follower 01a get positions after: %v", err)
		}
		for _, p := range posAfter.Net {
			if p.Tradingsymbol == "NIFTY26OCTFUT" && p.Quantity != 0 {
				t.Errorf("expected NIFTY26OCTFUT net quantity 0, got %d", p.Quantity)
			}
		}

		// 4. Verify Master 01 positions are untouched
		mPos, err := mCli1.GetPositions()
		if err != nil {
			t.Fatalf("master 01 get positions: %v", err)
		}
		var masterRelianceFound bool
		for _, p := range mPos.Net {
			if p.Tradingsymbol == "RELIANCE" && p.Quantity == 10 {
				masterRelianceFound = true
				break
			}
		}
		if !masterRelianceFound {
			t.Errorf("expected master 01 RELIANCE position to remain open (qty 10)")
		}
	})

	t.Run("Follower_SquareOff_SelectiveSymbols", func(t *testing.T) {
		fCliA := h.FollowerClient("follow01a")
		// Buy NIFTY26OCTFUT and RELIANCE
		_, err := fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange:        "NFO",
			Tradingsymbol:   "NIFTY26OCTFUT",
			TransactionType: "BUY",
			OrderType:       "MARKET",
			Quantity:        75,
			Product:         "NRML",
		})
		if err != nil {
			t.Fatalf("place buy nifty: %v", err)
		}
		_, err = fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange:        "NSE",
			Tradingsymbol:   "RELIANCE",
			TransactionType: "BUY",
			OrderType:       "MARKET",
			Quantity:        15,
			Product:         "CNC",
		})
		if err != nil {
			t.Fatalf("place buy reliance: %v", err)
		}

		// Square-off only RELIANCE
		reqBody := map[string]any{
			"symbols": []string{"RELIANCE"},
		}
		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01AID), reqBody)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("square-off selective failed: status=%d, body=%s, err=%v", resp.StatusCode, string(body), err)
		}

		pos, err := fCliA.GetPositions()
		if err != nil {
			t.Fatalf("get positions: %v", err)
		}
		for _, p := range pos.Net {
			if p.Tradingsymbol == "RELIANCE" && p.Quantity != 0 {
				t.Errorf("expected RELIANCE to be 0, got %d", p.Quantity)
			}
			if p.Tradingsymbol == "NIFTY26OCTFUT" && p.Quantity <= 0 {
				t.Errorf("expected NIFTY26OCTFUT to still be open, got %d", p.Quantity)
			}
		}

		// Flatten follower 01A before next test
		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01AID), map[string]any{})
	})

	t.Run("Group_SquareOff_MasterCascadesToFollowers", func(t *testing.T) {
		mCli1 := h.MasterClient("master01")
		fCliA := h.FollowerClient("follow01a")

		// First ensure group starts completely flat
		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
		time.Sleep(100 * time.Millisecond)

		ordersBefore, _ := fCliA.GetOrders()
		prevOrderCount := len(ordersBefore)

		// 1. Place position on Master01
		_, err := mCli1.PlaceOrder("regular", sdk.OrderParams{
			Exchange:        "NFO",
			Tradingsymbol:   "NIFTY26OCTFUT",
			TransactionType: "BUY",
			OrderType:       "MARKET",
			Quantity:        75,
			Product:         "NRML",
		})
		if err != nil {
			t.Fatalf("place master order: %v", err)
		}

		// Wait specifically for follower 01A to receive the newly fanned out BUY order
		var fReceivedNewOrder bool
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			currentOrders, err := fCliA.GetOrders()
			if err == nil && len(currentOrders) > prevOrderCount {
				for _, o := range currentOrders {
					if o.Tradingsymbol == "NIFTY26OCTFUT" && o.TransactionType == "BUY" && o.Status == "COMPLETE" {
						fReceivedNewOrder = true
						break
					}
				}
			}
			if fReceivedNewOrder {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !fReceivedNewOrder {
			t.Fatalf("timed out waiting for follower 01a to receive master fan-out order")
		}

		// 2. Execute Group Square-Off
		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("group square-off failed: status=%d, body=%s, err=%v", resp.StatusCode, string(body), err)
		}

		var res map[string]any
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if res["status"] != "completed" {
			t.Errorf("expected group status completed, got %v", res["status"])
		}

		// Verify Master01 has 0 net position for NIFTY26OCTFUT
		mPos, err := mCli1.GetPositions()
		if err != nil {
			t.Fatalf("get master positions: %v", err)
		}
		for _, p := range mPos.Net {
			if p.Tradingsymbol == "NIFTY26OCTFUT" && p.Quantity != 0 {
				t.Errorf("expected Master NIFTY26OCTFUT to be 0, got %d", p.Quantity)
			}
		}

		// Verify Follower01A has 0 net position for NIFTY26OCTFUT
		fPos, err := fCliA.GetPositions()
		if err != nil {
			t.Fatalf("get follower positions: %v", err)
		}
		for _, p := range fPos.Net {
			if p.Tradingsymbol == "NIFTY26OCTFUT" && p.Quantity != 0 {
				t.Errorf("expected Follower NIFTY26OCTFUT to be 0, got %d", p.Quantity)
			}
		}

		// Sleep briefly to ensure any postbacks from master squareoff order have been processed
		// and DID NOT trigger duplicate follower orders
		time.Sleep(500 * time.Millisecond)

		fPosAfter, _ := fCliA.GetPositions()
		for _, p := range fPosAfter.Net {
			if p.Tradingsymbol == "NIFTY26OCTFUT" && p.Quantity != 0 {
				t.Errorf("follower got corrupted/flipped into position: %d after master postback", p.Quantity)
			}
		}
	})

	t.Run("Group_SquareOff_SkipsDisabledFollower", func(t *testing.T) {
		mCli1 := h.MasterClient("master01")
		fCliB := h.FollowerClient("follow01b") // disabled follower

		// Ensure follow01b is disabled
		_, _, _ = h.EnvoyAPI(http.MethodPatch, "/api/v1/accounts/"+Follow01BID, map[string]any{"enabled": false})

		// 1. Follower 01B opens a direct position: BUY 50 RELIANCE
		_, err := fCliB.PlaceOrder("regular", sdk.OrderParams{
			Exchange:        "NSE",
			Tradingsymbol:   "RELIANCE",
			TransactionType: "BUY",
			OrderType:       "MARKET",
			Quantity:        50,
			Product:         "CNC",
		})
		if err != nil {
			t.Fatalf("place follower buy order: %v", err)
		}

		// Master opens a position
		_, err = mCli1.PlaceOrder("regular", sdk.OrderParams{
			Exchange:        "NSE",
			Tradingsymbol:   "RELIANCE",
			TransactionType: "BUY",
			OrderType:       "MARKET",
			Quantity:        50,
			Product:         "CNC",
		})
		if err != nil {
			t.Fatalf("place master buy order: %v", err)
		}

		// 2. Direct account square-off on disabled follower must return HTTP 400
		resp, _, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01BID), map[string]any{})
		if err != nil {
			t.Fatalf("direct square-off call failed: %v", err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("expected 400 Bad Request for disabled follower square-off, got %d", resp.StatusCode)
		}

		// 3. Group square-off must NOT square off Follower 01B
		gResp, gBody, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
		if err != nil || gResp.StatusCode != http.StatusOK {
			t.Fatalf("group square-off failed: status=%d, body=%s, err=%v", gResp.StatusCode, string(gBody), err)
		}

		// Follower 01B must still have open position
		bPos, err := fCliB.GetPositions()
		if err != nil {
			t.Fatalf("get follower positions: %v", err)
		}
		var fBStillOpen bool
		for _, p := range bPos.Net {
			if p.Tradingsymbol == "RELIANCE" && p.Quantity == 50 {
				fBStillOpen = true
				break
			}
		}
		if !fBStillOpen {
			t.Errorf("expected disabled follower 01B to retain open position, got %+v", bPos.Net)
		}

		// Cleanup: temporarily re-enable follow01b and square off
		_, _, _ = h.EnvoyAPI(http.MethodPatch, "/api/v1/accounts/"+Follow01BID, map[string]any{"enabled": true})
		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01BID), map[string]any{})
		_, _, _ = h.EnvoyAPI(http.MethodPatch, "/api/v1/accounts/"+Follow01BID, map[string]any{"enabled": false})
	})
}

func TestE2E_SquareOff_Extended(t *testing.T) {
	h := NewHarness(t)

	if err := h.AdminSDK.SetExecutionMode("instant"); err != nil {
		t.Fatalf("set execution mode: %v", err)
	}

	t.Run("Follower_SquareOff_ShortPosition", func(t *testing.T) {
		fCliA := h.FollowerClient("follow01a")
		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01AID), map[string]any{})

		if _, err := fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", TransactionType: "SELL", OrderType: "MARKET", Quantity: 75, Product: "NRML",
		}); err != nil {
			t.Fatalf("place follower short order: %v", err)
		}

		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01AID), map[string]any{})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("square-off short failed: status=%d, body=%s, err=%v", resp.StatusCode, string(body), err)
		}

		var res domain.SquareOffResult
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if res.Status != "completed" || res.PositionsSquaredOff != 1 || len(res.Orders) != 1 || res.Orders[0].Side != "BUY" {
			t.Errorf("expected BUY square-off order, got %+v", res)
		}

		pos, _ := fCliA.GetPositions()
		for _, p := range pos.Net {
			if p.Tradingsymbol == "NIFTY26OCTFUT" && p.Quantity != 0 {
				t.Errorf("expected NIFTY26OCTFUT net qty 0, got %d", p.Quantity)
			}
		}
	})

	t.Run("Master_SingleAccount_SquareOff_DoesNotCascade", func(t *testing.T) {
		mCli1 := h.MasterClient("master01")

		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
		time.Sleep(150 * time.Millisecond)

		if _, err := mCli1.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 10, Product: "CNC",
		}); err != nil {
			t.Fatalf("place master order: %v", err)
		}
		time.Sleep(300 * time.Millisecond)

		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Master01ID), map[string]any{})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("master square-off failed: status=%d, body=%s, err=%v", resp.StatusCode, string(body), err)
		}

		var res domain.SquareOffResult
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if res.Role != "master" || len(res.Orders) != 1 || res.Orders[0].AccountID.String() != Master01ID {
			t.Errorf("expected single-account square-off to place order only on master, got %+v", res.Orders)
		}

		mPos, _ := mCli1.GetPositions()
		for _, p := range mPos.Net {
			if p.Tradingsymbol == "RELIANCE" && p.Quantity != 0 {
				t.Errorf("expected master RELIANCE 0, got %d", p.Quantity)
			}
		}

		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
	})

	t.Run("Group_SquareOff_SelectiveSymbols_PreservesOtherPositionsAndImbalance", func(t *testing.T) {
		mCli1 := h.MasterClient("master01")
		fCliA := h.FollowerClient("follow01a")

		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
		time.Sleep(150 * time.Millisecond)

		if _, err := mCli1.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 10, Product: "CNC",
		}); err != nil {
			t.Fatalf("place master reliance: %v", err)
		}
		if _, err := mCli1.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", TransactionType: "BUY", OrderType: "MARKET", Quantity: 75, Product: "NRML",
		}); err != nil {
			t.Fatalf("place master nifty: %v", err)
		}
		time.Sleep(300 * time.Millisecond)

		// Create rogue drift on follow01a for NIFTY26OCTFUT so imbalance is true
		if _, err := fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", TransactionType: "BUY", OrderType: "MARKET", Quantity: 75, Product: "NRML",
		}); err != nil {
			t.Fatalf("place rogue nifty: %v", err)
		}
		_, _, _ = h.EnvoyAPI(http.MethodGet, fmt.Sprintf("/api/v1/groups/%s/positions/rebalance/diff", Group01ID), nil)

		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{
			"symbols": []string{" reliance "},
		})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("selective group square-off failed: status=%d, body=%s, err=%v", resp.StatusCode, string(body), err)
		}

		mPos, _ := mCli1.GetPositions()
		var niftyMasterQty int
		for _, p := range mPos.Net {
			if p.Tradingsymbol == "RELIANCE" && p.Quantity != 0 {
				t.Errorf("expected master RELIANCE 0, got %d", p.Quantity)
			}
			if p.Tradingsymbol == "NIFTY26OCTFUT" {
				niftyMasterQty = p.Quantity
			}
		}
		if niftyMasterQty != 75 {
			t.Errorf("expected master NIFTY26OCTFUT to remain 75, got %d", niftyMasterQty)
		}

		// Imbalance must still be true because selective square-off does not clear group imbalance
		_, gBody, _ := h.EnvoyAPI(http.MethodGet, "/api/v1/groups/"+Group01ID, nil)
		var gDetail struct {
			HasImbalance bool `json:"hasImbalance"`
		}
		_ = json.Unmarshal(gBody, &gDetail)
		if !gDetail.HasImbalance {
			t.Errorf("expected hasImbalance = true after selective symbol square-off")
		}

		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/groups/%s/positions/square-off", Group01ID), map[string]any{})
	})

	t.Run("PendingOpenOrders_CancelledBeforeSquareOff", func(t *testing.T) {
		fCliA := h.FollowerClient("follow01a")

		if err := h.AdminSDK.SetExecutionMode("manual"); err != nil {
			t.Fatalf("set manual mode: %v", err)
		}
		defer func() { _ = h.AdminSDK.SetExecutionMode("instant") }()

		openResp, err := fCliA.PlaceOrder("regular", sdk.OrderParams{
			Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "LIMIT", Quantity: 5, Price: 2300, Product: "CNC",
		})
		if err != nil {
			t.Fatalf("place open limit order: %v", err)
		}

		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01AID), map[string]any{})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("square-off failed: status=%d, body=%s, err=%v", resp.StatusCode, string(body), err)
		}

		var res domain.SquareOffResult
		_ = json.Unmarshal(body, &res)
		if res.CancelledOrders < 1 {
			t.Errorf("expected cancelled_orders >= 1, got %d", res.CancelledOrders)
		}

		orders, _ := fCliA.GetOrders()
		var foundCancelled bool
		for _, o := range orders {
			if o.OrderID == openResp.OrderID && o.Status == "CANCELLED" {
				foundCancelled = true
			}
		}
		if !foundCancelled {
			t.Errorf("expected open limit order %s to be CANCELLED", openResp.OrderID)
		}
	})

	t.Run("MultiSymbol_SameSecond_SquareOff_PersistsAllOrders", func(t *testing.T) {
		fCliA := h.FollowerClient("follow01a")
		_, _, _ = h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01AID), map[string]any{})

		var beforeCount int
		_ = h.DB.QueryRow(context.Background(), `
			SELECT COUNT(*) FROM follower_orders WHERE follower_id = $1 AND origin = 'square_off'
		`, Follow01AID).Scan(&beforeCount)

		for _, op := range []sdk.OrderParams{
			{Exchange: "NSE", Tradingsymbol: "RELIANCE", TransactionType: "BUY", OrderType: "MARKET", Quantity: 10, Product: "CNC"},
			{Exchange: "NFO", Tradingsymbol: "NIFTY26OCTFUT", TransactionType: "BUY", OrderType: "MARKET", Quantity: 75, Product: "NRML"},
		} {
			if _, err := fCliA.PlaceOrder("regular", op); err != nil {
				t.Fatalf("place order %s: %v", op.Tradingsymbol, err)
			}
		}

		resp, body, err := h.EnvoyAPI(http.MethodPost, fmt.Sprintf("/api/v1/accounts/%s/positions/square-off", Follow01AID), map[string]any{})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("multi-symbol square-off failed: status=%d, body=%s, err=%v", resp.StatusCode, string(body), err)
		}

		var afterCount int
		if err := h.DB.QueryRow(context.Background(), `
			SELECT COUNT(*) FROM follower_orders WHERE follower_id = $1 AND origin = 'square_off' AND broker_order_id IS NOT NULL AND placed_qty > 0
		`, Follow01AID).Scan(&afterCount); err != nil {
			t.Fatalf("query follower_orders: %v", err)
		}
		if afterCount-beforeCount != 2 {
			t.Errorf("expected 2 new placed square_off rows in follower_orders, got %d", afterCount-beforeCount)
		}
	})

	t.Run("Validation_And_NotFound", func(t *testing.T) {
		badUUID := "not-a-uuid"
		missingUUID := "99999999-9999-9999-9999-999999999999"

		for _, tc := range []struct {
			path string
			raw  string
			want int
		}{
			{"/api/v1/groups/" + badUUID + "/positions/square-off", "{}", http.StatusBadRequest},
			{"/api/v1/accounts/" + badUUID + "/positions/square-off", "{}", http.StatusBadRequest},
			{"/api/v1/groups/" + Group01ID + "/positions/square-off", "{bad-json", http.StatusBadRequest},
			{"/api/v1/accounts/" + Follow01AID + "/positions/square-off", "{bad-json", http.StatusBadRequest},
			{"/api/v1/groups/" + missingUUID + "/positions/square-off", "{}", http.StatusNotFound},
			{"/api/v1/accounts/" + missingUUID + "/positions/square-off", "{}", http.StatusNotFound},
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

