//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	"envoytrade/internal/domain"

	"testbroker/sdk"
)

func TestE2E_LimitOrderPlacementVsFillTimestamp(t *testing.T) {
	h := NewHarness(t)
	ctx := context.Background()

	// Switch testbroker to manual mode so LIMIT orders stay OPEN until filled.
	if err := h.AdminSDK.SetExecutionMode("manual"); err != nil {
		t.Fatalf("set execution mode manual: %v", err)
	}
	t.Cleanup(func() {
		_ = h.AdminSDK.SetExecutionMode("instant")
	})

	masterCli := h.MasterClient("master01")
	resp, err := masterCli.PlaceOrder("regular", sdk.OrderParams{
		Exchange:        "MCX",
		Tradingsymbol:   "CRUDEOIL21SEP26",
		TransactionType: "SELL",
		Product:         "NRML",
		OrderType:       "LIMIT",
		Quantity:        200,
		Price:           9500.0,
		Tag:             "e2e-limit-ts",
	})
	if err != nil {
		t.Fatalf("PlaceOrder LIMIT failed: %v", err)
	}

	// Backdate order placement timestamp to 2 hours ago while still OPEN.
	twoHoursAgo := domain.FormatIST(time.Now().Add(-2 * time.Hour))
	if err := h.AdminSDK.SetOrderTimestamps(resp.OrderID, twoHoursAgo, ""); err != nil {
		t.Fatalf("SetOrderTimestamps failed: %v", err)
	}

	// Verify open LIMIT order is NOT copied yet.
	time.Sleep(300 * time.Millisecond)
	fillsBefore, err := h.GetMasterFills(ctx, Master01ID)
	if err != nil {
		t.Fatalf("GetMasterFills before fill: %v", err)
	}
	for _, mf := range fillsBefore {
		if mf.BrokerOrderID == resp.OrderID {
			t.Fatalf("open LIMIT order %s should not be recorded as master_fill before fill", resp.OrderID)
		}
	}

	// Now fill the LIMIT order; testbroker sets exchange_update_timestamp = now.
	if err := h.AdminSDK.ManualFill(resp.OrderID, 9500.0); err != nil {
		t.Fatalf("ManualFill failed: %v", err)
	}

	var mf *MasterFillRow
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		fills, err := h.GetMasterFills(ctx, Master01ID)
		if err == nil {
			for i := range fills {
				if fills[i].BrokerOrderID == resp.OrderID {
					mf = &fills[i]
					break
				}
			}
		}
		if mf != nil && mf.DispatchState == "dispatched" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if mf == nil {
		t.Fatalf("master fill for order %s not found within timeout", resp.OrderID)
	}
	if mf.DispatchState != "dispatched" {
		t.Errorf("dispatch_state = %s, want dispatched", mf.DispatchState)
	}

	// Confirm persisted master_fills.order_timestamp reflects the fill/update time (~now), NOT T-2h.
	var storedTS time.Time
	err = h.DB.QueryRow(ctx, `SELECT order_timestamp FROM master_fills WHERE id = $1`, mf.ID).Scan(&storedTS)
	if err != nil {
		t.Fatalf("query order_timestamp: %v", err)
	}
	if time.Since(storedTS) > 2*time.Minute {
		t.Errorf("stored order_timestamp = %v, want fill time (~now), not placement time (%s)", storedTS, twoHoursAgo)
	}

	// Confirm follower received copy-trade order.
	var matched int
	fDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(fDeadline) {
		fOrders, err := h.GetFollowerOrders(ctx, Follow01CID)
		if err == nil {
			for _, fo := range fOrders {
				if fo.MasterFillID == mf.ID {
					matched++
				}
			}
		}
		if matched > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if matched == 0 {
		t.Fatal("expected follower01c order for filled LIMIT order")
	}

	// Sanity check API health still 200.
	httpResp, _, err := h.EnvoyAPI(http.MethodGet, "/api/v1/auth/me", nil)
	if err != nil || httpResp.StatusCode != http.StatusOK {
		t.Errorf("auth/me check failed: status=%v err=%v", httpResp, err)
	}
}
