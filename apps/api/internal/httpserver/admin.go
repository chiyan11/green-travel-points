package httpserver

import (
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"greentravelpoints/internal/app"
)

type adminHandler struct {
	store  app.AdminStore
	logger *slog.Logger
}

// listProducts 后台商品列表：GET /api/v1/admin/products?status=&keyword=&page=
func (h adminHandler) listProducts(w http.ResponseWriter, r *http.Request) {
	page, pageSize, ok := parsePaging(w, r)
	if !ok {
		return
	}
	res, err := h.store.ListAllProducts(r.Context(), app.AdminProductQuery{
		Page:     page,
		PageSize: pageSize,
		Status:   strings.TrimSpace(r.URL.Query().Get("status")),
		Keyword:  strings.TrimSpace(r.URL.Query().Get("keyword")),
	})
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, res)
}

// createProduct 新建商品：POST /api/v1/admin/products
func (h adminHandler) createProduct(w http.ResponseWriter, r *http.Request) {
	var req app.AdminProductInput
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Category = strings.TrimSpace(req.Category)
	for i := range req.SKUs {
		req.SKUs[i].Name = strings.TrimSpace(req.SKUs[i].Name)
	}
	if err := app.ValidateProductInput(req); err != nil {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument,
			"商品字段不合法：检查必填项、长度上限（名称 128 / 描述 500 / 分类 32 / 图片链接 255 / SKU 名称 64）与 SKU 唯一性")
		return
	}
	p, err := h.store.CreateProduct(r.Context(), req)
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	WriteJSON(w, http.StatusCreated, Envelope{Code: CodeOK, Message: "created", Data: p})
}

// updateProduct 更新商品（含上下架）：PATCH /api/v1/admin/products/{id}
func (h adminHandler) updateProduct(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument, "商品 ID 非法")
		return
	}
	var req app.ProductUpdate
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := app.ValidateProductUpdate(req); err != nil {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument,
			"商品字段不合法：名称最长 128、描述最长 500、分类最长 32、图片链接最长 255，状态只能是 DRAFT/ONLINE/OFFLINE")
		return
	}
	p, err := h.store.UpdateProduct(r.Context(), id, req)
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, p)
}

type stockRequest struct {
	Stock int `json:"stock"`
}

// setStock 设置 SKU 库存：PUT /api/v1/admin/skus/{id}/stock
func (h adminHandler) setStock(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument, "SKU ID 非法")
		return
	}
	var req stockRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Stock < 0 {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument, "stock 不能为负")
		return
	}
	sku, err := h.store.SetSKUStock(r.Context(), id, req.Stock)
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, sku)
}

// listOrders 后台订单列表：GET /api/v1/admin/orders?status=&page=
func (h adminHandler) listOrders(w http.ResponseWriter, r *http.Request) {
	page, pageSize, ok := parsePaging(w, r)
	if !ok {
		return
	}
	res, err := h.store.ListAllOrders(r.Context(), app.AdminOrderQuery{
		Page:     page,
		PageSize: pageSize,
		Status:   strings.TrimSpace(r.URL.Query().Get("status")),
	})
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, res)
}

func (h adminHandler) listDeadLetters(w http.ResponseWriter, r *http.Request) {
	page, pageSize, ok := parsePaging(w, r)
	if !ok {
		return
	}
	res, err := h.store.ListDeadLetters(r.Context(), page, pageSize)
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, res)
}

func (h adminHandler) replayDeadLetter(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument, "事件 ID 非法")
		return
	}
	if err := h.store.ReplayDeadLetter(r.Context(), id); err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, map[string]int64{"id": id})
}

// transition 按状态机流转订单：POST /api/v1/admin/orders/{id}/{action}
// action ∈ confirm(→PAID) / ship(→SHIPPED) / complete(→COMPLETED)
func (h adminHandler) transition(action, target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if err != nil || id <= 0 {
			Fail(w, http.StatusBadRequest, CodeInvalidArgument, "订单 ID 非法")
			return
		}
		var body struct {
			Reason string `json:"reason"`
		}
		if err := decodeJSONOptional(w, r, &body); err != nil {
			failDecode(w, err)
			return
		}
		order, err := h.store.TransitionOrder(r.Context(), id, target, body.Reason)
		if err != nil {
			failFromStore(w, h.logger, err)
			return
		}
		OK(w, order)
	}
}

// reconcile 积分对账：GET /api/v1/admin/points/reconcile
func (h adminHandler) reconcile(w http.ResponseWriter, r *http.Request) {
	res, err := h.store.ReconcilePoints(r.Context())
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, res)
}

// expirePoints 手动触发积分过期清算：POST /api/v1/admin/points/expire
// 请求体 {"reason":"月末清算"}；reason 必填（BR-14 审计要求）。
// 把 expires_at <= NOW() 的 ACTIVE 批次置为 EXPIRED、写 EXPIRE 流水并扣余额。
func (h adminHandler) expirePoints(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	if err := decodeJSONOptional(w, r, &body); err != nil {
		failDecode(w, err)
		return
	}
	body.Reason = strings.TrimSpace(body.Reason)
	if body.Reason == "" {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument, "reason 必填（过期清算需要写入审计）")
		return
	}
	res, err := h.store.ExpirePoints(r.Context(), UserID(r.Context()), body.Reason)
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, res)
}

// listConfig 系统参数列表：GET /api/v1/admin/config
// 返回 sys_config 全部参数（键 / 值 / 值类型 / 说明），值一律为字符串。
func (h adminHandler) listConfig(w http.ResponseWriter, r *http.Request) {
	items, err := h.store.ListConfig(r.Context())
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, items)
}

// updateConfig 批量修改系统参数：PUT /api/v1/admin/config
// 请求体 {"reason":"答辩前调低每日上限","items":[{"key":"daily_points_cap","value":"10"}]}；
// reason 必填（BR-14），整批要么全成、要么全回滚；返回更新后的全量参数。
func (h adminHandler) updateConfig(w http.ResponseWriter, r *http.Request) {
	var req app.ConfigUpdateInput
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument, "reason 必填（参数变更需要写入审计）")
		return
	}
	if len(req.Items) == 0 {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument, "items 不能为空")
		return
	}
	for _, it := range req.Items {
		if strings.TrimSpace(it.Key) == "" || strings.TrimSpace(it.Value) == "" {
			Fail(w, http.StatusBadRequest, CodeInvalidArgument, "key / value 不能为空")
			return
		}
	}
	res, err := h.store.UpdateConfig(r.Context(), UserID(r.Context()), req.Reason, req.Items)
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, res)
}

// updateTravelMode 更新出行方式：PUT /api/v1/admin/travel-modes/{code}
// 可改 name / efBase / efActual / enabled；nil 字段不动；reason 必填（BR-14）。
func (h adminHandler) updateTravelMode(w http.ResponseWriter, r *http.Request) {
	var req app.TravelModeUpdate
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument, "reason 必填（出行方式变更需要写入审计）")
		return
	}
	if err := app.ValidateTravelModeUpdate(req); err != nil {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument,
			"至少要改一个字段；name 不能为空；efBase > 0；efActual ≥ 0")
		return
	}
	mode, err := h.store.UpdateTravelMode(r.Context(), UserID(r.Context()), chi.URLParam(r, "code"), req)
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, mode)
}

// adjustPoints 人工调增 / 调减积分：POST /api/v1/admin/points/adjust
// 请求体 {"userId":1001,"amount":-50,"reason":"刷分扣回"}；reason 必填（BR-14），变动写 audit_log。
func (h adminHandler) adjustPoints(w http.ResponseWriter, r *http.Request) {
	var req app.AdjustPointsInput
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if err := app.ValidateAdjustPoints(req); err != nil {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument,
			fmt.Sprintf("userId 必须为正、amount 非 0 且绝对值不超过 %d、reason 必填且不超过 255 字",
				app.MaxAdjustAmount))
		return
	}
	res, err := h.store.AdjustPoints(r.Context(), UserID(r.Context()), req)
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, res)
}

// cancelOrder 运营取消 PAID / SHIPPED 订单：POST /api/v1/admin/orders/{id}/cancel
// 请求体 {"reason":"用户申请退款"}；reason 必填（BR-14），按原路退积分、回补库存并写 ORDER_CANCEL 审计。
func (h adminHandler) cancelOrder(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument, "订单 id 非法")
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := decodeJSONOptional(w, r, &body); err != nil {
		failDecode(w, err)
		return
	}
	body.Reason = strings.TrimSpace(body.Reason)
	if body.Reason == "" {
		Fail(w, http.StatusBadRequest, CodeInvalidArgument, "reason 必填（取消订单需要写入审计）")
		return
	}
	order, err := h.store.AdminCancelOrder(r.Context(), UserID(r.Context()), id, body.Reason)
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, order)
}

// auditLogs 审计日志查询：GET /api/v1/admin/audit-logs?operatorId=&action=&targetType=&targetKey=&page=
// operatorId 一旦提供必须是正整数：解析失败不能退化成 0（0 在仓储层等于“不过滤”，
// 会把全量日志当成该操作人的记录返回）。
func (h adminHandler) auditLogs(w http.ResponseWriter, r *http.Request) {
	page, pageSize, ok := parsePaging(w, r)
	if !ok {
		return
	}
	var operatorID int64
	if raw := strings.TrimSpace(r.URL.Query().Get("operatorId")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			Fail(w, http.StatusBadRequest, CodeInvalidArgument, "operatorId 必须是正整数")
			return
		}
		operatorID = id
	}
	res, err := h.store.ListAuditLogs(r.Context(), app.AuditQuery{
		OperatorID: operatorID,
		Action:     strings.TrimSpace(r.URL.Query().Get("action")),
		TargetType: strings.TrimSpace(r.URL.Query().Get("targetType")),
		TargetKey:  strings.TrimSpace(r.URL.Query().Get("targetKey")),
		Page:       page,
		PageSize:   pageSize,
	})
	if err != nil {
		failFromStore(w, h.logger, err)
		return
	}
	OK(w, res)
}
