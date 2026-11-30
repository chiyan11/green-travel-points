package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"greentravelpoints/internal/app"
)

type fakeRoles struct {
	role string
	err  error
}

func (f fakeRoles) RoleOf(context.Context, int64) (string, error) { return f.role, f.err }

type fakeAdmin struct {
	products     app.Page[app.Product]
	orders       app.Page[app.Order]
	created      app.Product
	updated      app.Product
	sku          app.SKU
	config       []app.ConfigItem
	mode         app.TravelMode
	expire       app.ExpireResult
	adjust       app.AdjustResult
	audits       app.Page[app.AuditLog]
	transition   func(id int64, to, reason string) (app.Order, error)
	cancelOrder  func(operatorID, orderID int64, reason string) (app.Order, error)
	expireFn     func(operatorID int64, reason string) (app.ExpireResult, error)
	updateConfig func(operatorID int64, reason string, updates []app.ConfigUpdate) ([]app.ConfigItem, error)
	updateMode   func(operatorID int64, code string, in app.TravelModeUpdate) (app.TravelMode, error)
	adjustFn     func(operatorID int64, in app.AdjustPointsInput) (app.AdjustResult, error)
	auditFn      func(q app.AuditQuery) (app.Page[app.AuditLog], error)
	deadLetters  app.Page[app.OutboxDeadLetter]
	deadLetterFn func(page, pageSize int) (app.Page[app.OutboxDeadLetter], error)
	replayFn     func(id int64) error
	reconcile    app.ReconcileResult
	err          error
}

func (f fakeAdmin) ListAllProducts(context.Context, app.AdminProductQuery) (app.Page[app.Product], error) {
	return f.products, f.err
}

func (f fakeAdmin) CreateProduct(context.Context, app.AdminProductInput) (app.Product, error) {
	return f.created, f.err
}

func (f fakeAdmin) UpdateProduct(context.Context, int64, app.ProductUpdate) (app.Product, error) {
	return f.updated, f.err
}

func (f fakeAdmin) SetSKUStock(context.Context, int64, int) (app.SKU, error) {
	return f.sku, f.err
}

func (f fakeAdmin) ListAllOrders(context.Context, app.AdminOrderQuery) (app.Page[app.Order], error) {
	return f.orders, f.err
}

func (f fakeAdmin) TransitionOrder(_ context.Context, id int64, to, reason string) (app.Order, error) {
	if f.transition != nil {
		return f.transition(id, to, reason)
	}
	return app.Order{ID: id, Status: to}, nil
}

func (f fakeAdmin) ReconcilePoints(context.Context) (app.ReconcileResult, error) {
	return f.reconcile, f.err
}

func (f fakeAdmin) ListConfig(context.Context) ([]app.ConfigItem, error) {
	return f.config, f.err
}

func (f fakeAdmin) UpdateConfig(_ context.Context, operatorID int64, reason string, updates []app.ConfigUpdate) ([]app.ConfigItem, error) {
	if f.updateConfig != nil {
		return f.updateConfig(operatorID, reason, updates)
	}
	return f.config, f.err
}

func (f fakeAdmin) UpdateTravelMode(_ context.Context, operatorID int64, code string, in app.TravelModeUpdate) (app.TravelMode, error) {
	if f.updateMode != nil {
		return f.updateMode(operatorID, code, in)
	}
	return f.mode, f.err
}

func (f fakeAdmin) ExpirePoints(_ context.Context, operatorID int64, reason string) (app.ExpireResult, error) {
	if f.expireFn != nil {
		return f.expireFn(operatorID, reason)
	}
	return f.expire, f.err
}

func (f fakeAdmin) AdminCancelOrder(_ context.Context, operatorID, orderID int64, reason string) (app.Order, error) {
	if f.cancelOrder != nil {
		return f.cancelOrder(operatorID, orderID, reason)
	}
	return app.Order{ID: orderID, Status: "CANCELLED", CancelReason: reason}, f.err
}

func (f fakeAdmin) AdjustPoints(_ context.Context, operatorID int64, in app.AdjustPointsInput) (app.AdjustResult, error) {
	if f.adjustFn != nil {
		return f.adjustFn(operatorID, in)
	}
	return f.adjust, f.err
}

func (f fakeAdmin) ListAuditLogs(_ context.Context, q app.AuditQuery) (app.Page[app.AuditLog], error) {
	if f.auditFn != nil {
		return f.auditFn(q)
	}
	return f.audits, f.err
}

func (f fakeAdmin) ListDeadLetters(_ context.Context, page, pageSize int) (app.Page[app.OutboxDeadLetter], error) {
	if f.deadLetterFn != nil {
		return f.deadLetterFn(page, pageSize)
	}
	return f.deadLetters, f.err
}

func (f fakeAdmin) ReplayDeadLetter(_ context.Context, id int64) error {
	if f.replayFn != nil {
		return f.replayFn(id)
	}
	return f.err
}

func newAdminRouter(admin app.AdminStore, roles app.RoleStore) http.Handler {
	return NewRouter(Options{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Env:            "test",
		AllowDevHeader: true,
		Admin:          admin,
		Roles:          roles,
		Catalog:        fakeCatalog{},
	})
}

func TestAdminRequiresUser(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodGet, "/api/v1/admin/products", "", nil)
	if rec.Code != http.StatusUnauthorized || env.Code != CodeUnauthorized {
		t.Fatalf("期望 401/UNAUTHORIZED，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminDeadLettersAndReplay(t *testing.T) {
	var replayed int64
	admin := fakeAdmin{
		deadLetters: app.Page[app.OutboxDeadLetter]{
			Items: []app.OutboxDeadLetter{{ID: 7, Topic: "TripVerified", Attempts: 5}},
			Page:  1, PageSize: 20, Total: 1,
		},
		replayFn: func(id int64) error { replayed = id; return nil },
	}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	headers := map[string]string{"X-User-Id": "1002"}
	rec, env := doJSON(t, h, http.MethodGet, "/api/v1/admin/outbox/dead-letters", "", headers)
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("dead letters: status=%d code=%s", rec.Code, env.Code)
	}
	var page app.Page[app.OutboxDeadLetter]
	if err := json.Unmarshal(env.Data, &page); err != nil || page.Total != 1 || page.Items[0].ID != 7 {
		t.Fatalf("dead letter response = %+v, err=%v", page, err)
	}
	rec, env = doJSON(t, h, http.MethodPost, "/api/v1/admin/outbox/7/replay", "", headers)
	if rec.Code != http.StatusOK || env.Code != CodeOK || replayed != 7 {
		t.Fatalf("replay: status=%d code=%s id=%d", rec.Code, env.Code, replayed)
	}
}

func TestAdminDeadLetterReplayAuthorizationAndInput(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "CITIZEN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/outbox/7/replay", "",
		map[string]string{"X-User-Id": "1001"})
	if rec.Code != http.StatusForbidden || env.Code != CodeForbidden {
		t.Fatalf("expected admin-only endpoint, got %d/%s", rec.Code, env.Code)
	}
	h = newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
	rec, env = doJSON(t, h, http.MethodPost, "/api/v1/admin/outbox/0/replay", "",
		map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
		t.Fatalf("expected invalid event id, got %d/%s", rec.Code, env.Code)
	}
}

func TestAdminRejectsNonAdmin(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "CITIZEN"})
	rec, env := doJSON(t, h, http.MethodGet, "/api/v1/admin/products", "",
		map[string]string{"X-User-Id": "1001"})
	if rec.Code != http.StatusForbidden || env.Code != CodeForbidden {
		t.Fatalf("期望 403/FORBIDDEN，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminListProducts(t *testing.T) {
	admin := fakeAdmin{products: app.Page[app.Product]{
		Items: []app.Product{{ID: 1001, Name: "帆布袋", Status: "ONLINE", Stock: 10}},
		Page:  1, PageSize: 20, Total: 1,
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodGet, "/api/v1/admin/products?status=ONLINE", "",
		map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("期望 200/OK，实际 %d/%s", rec.Code, env.Code)
	}
	var page app.Page[app.Product]
	if err := json.Unmarshal(env.Data, &page); err != nil {
		t.Fatalf("解析 data 失败: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Status != "ONLINE" {
		t.Fatalf("返回商品不符: %+v", page)
	}
}

// 后台商品列表必须带 SKU 明细：否则「改库存」屏拿不到 skuId，只能只读展示。
func TestAdminListProductsIncludesSKUs(t *testing.T) {
	admin := fakeAdmin{products: app.Page[app.Product]{
		Items: []app.Product{{
			ID: 1003, Name: "环保水杯", Status: "DRAFT", PointsPrice: 120, Stock: 20,
			SKUs: []app.SKU{{ID: 2001, Name: "标准款", PointsPrice: 120, Stock: 20}},
		}},
		Page: 1, PageSize: 20, Total: 1,
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodGet, "/api/v1/admin/products", "",
		map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("期望 200/OK，实际 %d/%s", rec.Code, env.Code)
	}
	var page struct {
		Items []struct {
			SKUs []app.SKU `json:"skus"`
		} `json:"items"`
	}
	if err := json.Unmarshal(env.Data, &page); err != nil {
		t.Fatalf("解析 data 失败: %v", err)
	}
	if len(page.Items) != 1 || len(page.Items[0].SKUs) != 1 || page.Items[0].SKUs[0].ID != 2001 {
		t.Fatalf("列表未带 SKU 明细: %+v", page)
	}
}

func TestAdminCreateProductValidation(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
	cases := []string{
		`{"merchantId":1001,"name":"","category":"文创","skus":[{"name":"款","pointsPrice":100,"stock":1}]}`,
		`{"merchantId":1001,"name":"商品","category":"文创","skus":[]}`,
		`{"merchantId":1001,"name":"商品","category":"文创","skus":[{"name":"款","pointsPrice":0,"stock":1}]}`,
	}
	for _, body := range cases {
		rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/products", body,
			map[string]string{"X-User-Id": "1002"})
		if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
			t.Fatalf("body=%s 期望 400/INVALID_ARGUMENT，实际 %d/%s", body, rec.Code, env.Code)
		}
	}
}

func TestAdminTransitionIllegal(t *testing.T) {
	admin := fakeAdmin{transition: func(id int64, to, reason string) (app.Order, error) {
		return app.Order{}, app.ErrIllegalTransition
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/orders/9/ship", "",
		map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusConflict || env.Code != CodeIllegalTransition {
		t.Fatalf("期望 409/ILLEGAL_TRANSITION，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminTransitionOK(t *testing.T) {
	admin := fakeAdmin{transition: func(id int64, to, reason string) (app.Order, error) {
		if to != "SHIPPED" {
			t.Fatalf("目标状态 = %s, 期望 SHIPPED", to)
		}
		return app.Order{ID: id, Status: to}, nil
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/orders/9/ship", "",
		map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("期望 200/OK，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminReconcile(t *testing.T) {
	admin := fakeAdmin{reconcile: app.ReconcileResult{Accounts: 3, OK: true}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodGet, "/api/v1/admin/points/reconcile", "",
		map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var res app.ReconcileResult
	if err := json.Unmarshal(env.Data, &res); err != nil {
		t.Fatalf("解析 data 失败: %v", err)
	}
	if !res.OK || res.Accounts != 3 {
		t.Fatalf("对账结果不符: %+v", res)
	}
}

func TestAdminSetStockInvalid(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPut, "/api/v1/admin/skus/1/stock", `{"stock":-1}`,
		map[string]string{"X-User-Id": "1002"})
	_ = strings.TrimSpace("")
	if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
		t.Fatalf("期望 400/INVALID_ARGUMENT，实际 %d/%s", rec.Code, env.Code)
	}
}

var _ = httptest.NewRecorder

// ---------- UC-14 参数配置 ----------

func TestAdminListConfig(t *testing.T) {
	admin := fakeAdmin{config: []app.ConfigItem{
		{Key: "carbon_per_point", Value: "100", ValueType: "int", Description: "多少克碳减排量兑换 1 积分"},
		{Key: "daily_points_cap", Value: "500", ValueType: "int", Description: "单日可获得积分上限"},
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodGet, "/api/v1/admin/config", "",
		map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("期望 200/OK，实际 %d/%s", rec.Code, env.Code)
	}
	var items []app.ConfigItem
	if err := json.Unmarshal(env.Data, &items); err != nil {
		t.Fatalf("解析 data 失败: %v", err)
	}
	if len(items) != 2 || items[1].Key != "daily_points_cap" || items[1].Value != "500" {
		t.Fatalf("参数列表不符: %+v", items)
	}
}

func TestAdminUpdateConfigForbidden(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "CITIZEN"})
	rec, env := doJSON(t, h, http.MethodPut, "/api/v1/admin/config",
		`{"reason":"调低上限","items":[{"key":"daily_points_cap","value":"10"}]}`,
		map[string]string{"X-User-Id": "1001"})
	if rec.Code != http.StatusForbidden || env.Code != CodeForbidden {
		t.Fatalf("期望 403/FORBIDDEN，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminUpdateConfigOK(t *testing.T) {
	var got []app.ConfigUpdate
	var gotOperator int64
	var gotReason string
	admin := fakeAdmin{updateConfig: func(operatorID int64, reason string, updates []app.ConfigUpdate) ([]app.ConfigItem, error) {
		gotOperator = operatorID
		gotReason = reason
		got = updates
		return []app.ConfigItem{{Key: "daily_points_cap", Value: "10", ValueType: "int"}}, nil
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPut, "/api/v1/admin/config",
		`{"reason":"答辩前调低上限","items":[{"key":"daily_points_cap","value":"10"}]}`,
		map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("期望 200/OK，实际 %d/%s", rec.Code, env.Code)
	}
	if gotOperator != 1002 {
		t.Fatalf("操作人透传错误：got %d, 期望 1002（审计要用）", gotOperator)
	}
	if gotReason != "答辩前调低上限" {
		t.Fatalf("reason 透传错误：got %q", gotReason)
	}
	if len(got) != 1 || got[0].Key != "daily_points_cap" || got[0].Value != "10" {
		t.Fatalf("透传入参不符: %+v", got)
	}
	var items []app.ConfigItem
	if err := json.Unmarshal(env.Data, &items); err != nil {
		t.Fatalf("解析 data 失败: %v", err)
	}
	if len(items) != 1 || items[0].Value != "10" {
		t.Fatalf("返回参数不符: %+v", items)
	}
}

func TestAdminUpdateConfigInvalidBody(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
	cases := []string{
		`{"items":[{"key":"daily_points_cap","value":"10"}]}`,                           // 缺 reason
		`{"reason":"  ","items":[{"key":"daily_points_cap","value":"10"}]}`,             // reason 全空格
		`{"reason":"调低","items":[]}`,                                                    // 空批次
		`{"reason":"调低","items":[{"key":"","value":"10"}]}`,                             // 缺 key
		`{"reason":"调低","items":[{"key":"daily_points_cap","value":""}]}`,               // 缺 value
		`{"reason":"调低","items":[{"key":"daily_points_cap","value":"10","extra":1}]}`,   // 未知字段
		`{"reason":"调低","items":[{"key":"daily_points_cap","value":"10"}],"unknown":1}`, // 未知顶层字段
	}
	for _, body := range cases {
		rec, env := doJSON(t, h, http.MethodPut, "/api/v1/admin/config", body,
			map[string]string{"X-User-Id": "1002"})
		if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
			t.Fatalf("body=%s 期望 400/INVALID_ARGUMENT，实际 %d/%s", body, rec.Code, env.Code)
		}
	}
}

func TestAdminUpdateConfigUnknownKey(t *testing.T) {
	admin := fakeAdmin{updateConfig: func(int64, string, []app.ConfigUpdate) ([]app.ConfigItem, error) {
		return nil, fmt.Errorf("%w: 未知参数键 nope", app.ErrInvalidInput)
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPut, "/api/v1/admin/config",
		`{"reason":"试改未知键","items":[{"key":"nope","value":"1"}]}`, map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
		t.Fatalf("期望 400/INVALID_ARGUMENT，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminUpdateTravelModeOK(t *testing.T) {
	admin := fakeAdmin{updateMode: func(operatorID int64, code string, in app.TravelModeUpdate) (app.TravelMode, error) {
		if code != "bus" {
			t.Fatalf("code = %q, 期望 bus", code)
		}
		if in.EFActual == nil || *in.EFActual != 50 {
			t.Fatalf("efActual 未透传: %+v", in)
		}
		if in.Reason != "公交因子按实测调整" {
			t.Fatalf("reason 未透传: %q", in.Reason)
		}
		return app.TravelMode{Code: code, Name: "公交", EFBase: 192, EFActual: 50, Enabled: true}, nil
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPut, "/api/v1/admin/travel-modes/bus",
		`{"reason":"公交因子按实测调整","efActual":50}`, map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("期望 200/OK，实际 %d/%s", rec.Code, env.Code)
	}
	var mode app.TravelMode
	if err := json.Unmarshal(env.Data, &mode); err != nil {
		t.Fatalf("解析 data 失败: %v", err)
	}
	if mode.Code != "bus" || mode.EFActual != 50 || !mode.Enabled {
		t.Fatalf("返回出行方式不符: %+v", mode)
	}
}

func TestAdminUpdateTravelModeInvalid(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
	cases := []string{
		`{"efActual":1}`,                         // 缺 reason
		`{"reason":"调整"}`,                        // 空更新
		`{"reason":"调整","efActual":-1}`,          // 负排放因子
		`{"reason":"调整","efBase":0}`,             // 基准因子必须为正
		`{"reason":"调整","name":"  "}`,            // 空名称
		`{"reason":"调整","efActual":1,"foo":"x"}`, // 未知字段
	}
	for _, body := range cases {
		rec, env := doJSON(t, h, http.MethodPut, "/api/v1/admin/travel-modes/bus", body,
			map[string]string{"X-User-Id": "1002"})
		if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
			t.Fatalf("body=%s 期望 400/INVALID_ARGUMENT，实际 %d/%s", body, rec.Code, env.Code)
		}
	}
}

func TestAdminUpdateTravelModeNotFound(t *testing.T) {
	admin := fakeAdmin{updateMode: func(int64, string, app.TravelModeUpdate) (app.TravelMode, error) {
		return app.TravelMode{}, app.ErrNotFound
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPut, "/api/v1/admin/travel-modes/hoverboard",
		`{"reason":"下线旧出行方式","enabled":false}`, map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusNotFound || env.Code != CodeNotFound {
		t.Fatalf("期望 404/NOT_FOUND，实际 %d/%s", rec.Code, env.Code)
	}
}

// ---------- P3-3 积分过期清算 ----------

func TestAdminExpirePointsOK(t *testing.T) {
	var gotOperator int64
	var gotReason string
	admin := fakeAdmin{expireFn: func(operatorID int64, reason string) (app.ExpireResult, error) {
		gotOperator = operatorID
		gotReason = reason
		return app.ExpireResult{Batches: 2, Points: 150, Accounts: 1}, nil
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/points/expire",
		`{"reason":"月末清算过期积分"}`, map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("期望 200/OK，实际 %d/%s", rec.Code, env.Code)
	}
	var res app.ExpireResult
	if err := json.Unmarshal(env.Data, &res); err != nil {
		t.Fatalf("解析 data 失败: %v", err)
	}
	if res.Batches != 2 || res.Points != 150 || res.Accounts != 1 {
		t.Fatalf("清算结果不符: %+v", res)
	}
	if gotOperator != 1002 || gotReason != "月末清算过期积分" {
		t.Fatalf("操作人/理由未透传: operator=%d reason=%q", gotOperator, gotReason)
	}
}

func TestAdminExpirePointsRequiresReason(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
	for _, body := range []string{"", `{"reason":"  "}`} {
		rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/points/expire", body,
			map[string]string{"X-User-Id": "1002"})
		if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
			t.Fatalf("body=%q 期望 400/INVALID_ARGUMENT，实际 %d/%s", body, rec.Code, env.Code)
		}
	}
}

func TestAdminExpirePointsForbidden(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "CITIZEN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/points/expire", "",
		map[string]string{"X-User-Id": "1001"})
	if rec.Code != http.StatusForbidden || env.Code != CodeForbidden {
		t.Fatalf("期望 403/FORBIDDEN，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminExpirePointsInternalError(t *testing.T) {
	h := newAdminRouter(fakeAdmin{err: errors.New("db down")}, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/points/expire",
		`{"reason":"月末清算"}`, map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusInternalServerError || env.Code != CodeInternal {
		t.Fatalf("期望 500/INTERNAL，实际 %d/%s", rec.Code, env.Code)
	}
}

// ---------- P3-8 人工调账 + 审计查询 ----------

func TestAdminAdjustPointsOK(t *testing.T) {
	var gotOperator int64
	var gotInput app.AdjustPointsInput
	admin := fakeAdmin{adjustFn: func(operatorID int64, in app.AdjustPointsInput) (app.AdjustResult, error) {
		gotOperator = operatorID
		gotInput = in
		return app.AdjustResult{AccountID: 7, UserID: in.UserID, Balance: 950, AuditID: 42}, nil
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/points/adjust",
		`{"userId":1001,"amount":-50,"reason":"刷分扣回"}`,
		map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("期望 200/OK，实际 %d/%s", rec.Code, env.Code)
	}
	if gotOperator != 1002 {
		t.Fatalf("操作人 = %d，期望 1002（审计要记操作人）", gotOperator)
	}
	if gotInput.UserID != 1001 || gotInput.Amount != -50 || gotInput.Reason != "刷分扣回" {
		t.Fatalf("调账入参不符: %+v", gotInput)
	}
	var res app.AdjustResult
	if err := json.Unmarshal(env.Data, &res); err != nil {
		t.Fatalf("解析 data 失败: %v", err)
	}
	if res.Balance != 950 || res.AuditID != 42 {
		t.Fatalf("调账结果不符: %+v", res)
	}
}

func TestAdminAdjustPointsInvalid(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
	cases := []string{
		`{}`, // 全缺
		`{"userId":1001,"amount":0,"reason":"零值"}`,           // amount 必须非 0
		`{"userId":1001,"amount":10}`,                        // 缺理由（BR-14 必填）
		`{"userId":0,"amount":10,"reason":"缺用户"}`,            // 缺 userId
		`{"userId":1001,"amount":10,"reason":"x","extra":1}`, // 未知字段
		`{"userId":1001,"amount":1000001,"reason":"超上限"}`,    // 单笔上限 1,000,000
		`{"userId":1001,"amount":-1000001,"reason":"超下限"}`,   // 单笔下限 -1,000,000
	}
	for _, body := range cases {
		rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/points/adjust", body,
			map[string]string{"X-User-Id": "1002"})
		if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
			t.Fatalf("body=%s 期望 400/INVALID_ARGUMENT，实际 %d/%s", body, rec.Code, env.Code)
		}
	}
}

func TestAdminAdjustPointsInsufficient(t *testing.T) {
	admin := fakeAdmin{adjustFn: func(int64, app.AdjustPointsInput) (app.AdjustResult, error) {
		return app.AdjustResult{}, fmt.Errorf("%w: 余额不足", app.ErrInsufficientPoints)
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/points/adjust",
		`{"userId":1001,"amount":-99999,"reason":"超额扣减"}`,
		map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusConflict || env.Code != CodeInsufficientPoints {
		t.Fatalf("期望 409/INSUFFICIENT_POINTS，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminAdjustPointsForbidden(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "CITIZEN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/points/adjust",
		`{"userId":1001,"amount":10,"reason":"越权"}`,
		map[string]string{"X-User-Id": "1001"})
	if rec.Code != http.StatusForbidden || env.Code != CodeForbidden {
		t.Fatalf("期望 403/FORBIDDEN，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminAuditLogs(t *testing.T) {
	var gotQuery app.AuditQuery
	admin := fakeAdmin{auditFn: func(q app.AuditQuery) (app.Page[app.AuditLog], error) {
		gotQuery = q
		return app.Page[app.AuditLog]{
			Items: []app.AuditLog{{
				ID: 42, OperatorID: 1002, Action: "ADJUST", TargetType: "point_account",
				TargetKey: "1001", Amount: -50, BeforeValue: "1000", AfterValue: "950",
				Reason: "刷分扣回",
			}},
			Page: 1, PageSize: 20, Total: 1,
		}, nil
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodGet,
		"/api/v1/admin/audit-logs?operatorId=1002&action=adjust&targetType=point_account&targetKey=1001",
		"", map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("期望 200/OK，实际 %d/%s", rec.Code, env.Code)
	}
	if gotQuery.OperatorID != 1002 || gotQuery.Action != "adjust" ||
		gotQuery.TargetType != "point_account" || gotQuery.TargetKey != "1001" {
		t.Fatalf("检索条件透传不符: %+v", gotQuery)
	}
	var page app.Page[app.AuditLog]
	if err := json.Unmarshal(env.Data, &page); err != nil {
		t.Fatalf("解析 data 失败: %v", err)
	}
	if page.Total != 1 || page.Items[0].Action != "ADJUST" || page.Items[0].Reason != "刷分扣回" {
		t.Fatalf("审计列表不符: %+v", page)
	}
}

func TestAdminAuditLogsForbidden(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "CITIZEN"})
	rec, env := doJSON(t, h, http.MethodGet, "/api/v1/admin/audit-logs", "",
		map[string]string{"X-User-Id": "1001"})
	if rec.Code != http.StatusForbidden || env.Code != CodeForbidden {
		t.Fatalf("期望 403/FORBIDDEN，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminCreateProductLengthValidation(t *testing.T) {
	longName := strings.Repeat("名", 129)
	longDesc := strings.Repeat("d", 501)
	longCategory := strings.Repeat("类", 33)
	longImage := strings.Repeat("u", 256)
	longSKU := strings.Repeat("S", 65)
	validSKU := `{"name":"默认","pointsPrice":100,"stock":1}`
	cases := []struct {
		name string
		body string
	}{
		{"name too long", `{"merchantId":1,"name":"` + longName + `","category":"交通","skus":[` + validSKU + `]}`},
		{"description too long", `{"merchantId":1,"name":"ok","description":"` + longDesc + `","category":"交通","skus":[` + validSKU + `]}`},
		{"category too long", `{"merchantId":1,"name":"ok","category":"` + longCategory + `","skus":[` + validSKU + `]}`},
		{"image too long", `{"merchantId":1,"name":"ok","category":"交通","imageUrl":"` + longImage + `","skus":[` + validSKU + `]}`},
		{"sku too long", `{"merchantId":1,"name":"ok","category":"交通","skus":[{"name":"` + longSKU + `","pointsPrice":100,"stock":1}]}`},
		{"duplicate sku", `{"merchantId":1,"name":"ok","category":"交通","skus":[{"name":"默认","pointsPrice":100,"stock":1},{"name":"默认","pointsPrice":200,"stock":2}]}`},
		{"negative limit", `{"merchantId":1,"name":"ok","category":"交通","limitPerUser":-1,"skus":[` + validSKU + `]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
			rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/products", tc.body,
				map[string]string{"X-User-Id": "1"})
			if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
				t.Fatalf("期望 400/INVALID_ARGUMENT，实际 %d/%s", rec.Code, env.Code)
			}
		})
	}
}

func TestAdminCreateProductConflict(t *testing.T) {
	h := newAdminRouter(fakeAdmin{err: app.ErrConflict}, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/products",
		`{"merchantId":1,"name":"ok","category":"交通","skus":[{"name":"默认","pointsPrice":100,"stock":1}]}`,
		map[string]string{"X-User-Id": "1"})
	if rec.Code != http.StatusConflict || env.Code != CodeConflict {
		t.Fatalf("期望 409/CONFLICT，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminUpdateProductValidation(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPatch, "/api/v1/admin/products/1",
		`{"name":"`+strings.Repeat("名", 129)+`"}`,
		map[string]string{"X-User-Id": "1"})
	if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
		t.Fatalf("期望 400/INVALID_ARGUMENT，实际 %d/%s", rec.Code, env.Code)
	}
}

// ---------- P2-21 运营取消订单 ----------

func TestAdminCancelOrderOK(t *testing.T) {
	var gotOperator, gotOrderID int64
	var gotReason string
	admin := fakeAdmin{cancelOrder: func(operatorID, orderID int64, reason string) (app.Order, error) {
		gotOperator, gotOrderID, gotReason = operatorID, orderID, reason
		return app.Order{ID: orderID, Status: "CANCELLED", CancelReason: reason}, nil
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/orders/55/cancel",
		`{"reason":"用户申请退款"}`, map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusOK || env.Code != CodeOK {
		t.Fatalf("期望 200/OK，实际 %d/%s", rec.Code, env.Code)
	}
	if gotOperator != 1002 || gotOrderID != 55 || gotReason != "用户申请退款" {
		t.Fatalf("入参透传不符: operator=%d order=%d reason=%q", gotOperator, gotOrderID, gotReason)
	}
	var order app.Order
	if err := json.Unmarshal(env.Data, &order); err != nil {
		t.Fatalf("解析 data 失败: %v", err)
	}
	if order.Status != "CANCELLED" || order.CancelReason != "用户申请退款" {
		t.Fatalf("返回订单不符: %+v", order)
	}
}

func TestAdminCancelOrderInvalid(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "ADMIN"})
	cases := []struct{ path, body string }{
		{"/api/v1/admin/orders/abc/cancel", `{"reason":"退款"}`},      // 订单 id 非法
		{"/api/v1/admin/orders/0/cancel", `{"reason":"退款"}`},        // 订单 id 必须为正
		{"/api/v1/admin/orders/55/cancel", ""},                      // 缺 reason
		{"/api/v1/admin/orders/55/cancel", `{"reason":"  "}`},       // reason 全空格
		{"/api/v1/admin/orders/55/cancel", `{"reason":"退款","x":1}`}, // 未知字段
	}
	for _, tc := range cases {
		rec, env := doJSON(t, h, http.MethodPost, tc.path, tc.body,
			map[string]string{"X-User-Id": "1002"})
		if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
			t.Fatalf("%s body=%q 期望 400/INVALID_ARGUMENT，实际 %d/%s", tc.path, tc.body, rec.Code, env.Code)
		}
	}
}

func TestAdminCancelOrderIllegalTransition(t *testing.T) {
	admin := fakeAdmin{cancelOrder: func(int64, int64, string) (app.Order, error) {
		return app.Order{}, app.ErrIllegalTransition
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/orders/55/cancel",
		`{"reason":"已完成的单不能退"}`, map[string]string{"X-User-Id": "1002"})
	if rec.Code != http.StatusConflict || env.Code != CodeIllegalTransition {
		t.Fatalf("期望 409/ILLEGAL_TRANSITION，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminCancelOrderForbidden(t *testing.T) {
	h := newAdminRouter(fakeAdmin{}, fakeRoles{role: "CITIZEN"})
	rec, env := doJSON(t, h, http.MethodPost, "/api/v1/admin/orders/55/cancel",
		`{"reason":"越权退款"}`, map[string]string{"X-User-Id": "1001"})
	if rec.Code != http.StatusForbidden || env.Code != CodeForbidden {
		t.Fatalf("期望 403/FORBIDDEN，实际 %d/%s", rec.Code, env.Code)
	}
}

func TestAdminAuditLogsRejectsInvalidOperator(t *testing.T) {
	admin := fakeAdmin{auditFn: func(app.AuditQuery) (app.Page[app.AuditLog], error) {
		t.Fatal("operatorId 非法时不应进入仓储层（0 等于不过滤）")
		return app.Page[app.AuditLog]{}, nil
	}}
	h := newAdminRouter(admin, fakeRoles{role: "ADMIN"})
	for _, raw := range []string{"abc", "0", "-3", "1.5"} {
		rec, env := doJSON(t, h, http.MethodGet, "/api/v1/admin/audit-logs?operatorId="+raw, "",
			map[string]string{"X-User-Id": "1002"})
		if rec.Code != http.StatusBadRequest || env.Code != CodeInvalidArgument {
			t.Fatalf("operatorId=%s 期望 400/INVALID_ARGUMENT，实际 %d/%s", raw, rec.Code, env.Code)
		}
	}
}
