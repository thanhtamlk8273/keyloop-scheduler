package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"keyloop-scheduler/api"
	"keyloop-scheduler/internal/booking"
	httpapi "keyloop-scheduler/internal/http"
	"keyloop-scheduler/internal/observability"
	"keyloop-scheduler/web"
)

func newHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	metrics := observability.NewMetrics()
	metrics.RegisterPool(pool) // same wiring as cmd/server
	srv := httpapi.New(httpapi.Config{
		Service: newService(booking.WithObserver(metrics)),
		DB:      pool, Metrics: metrics,
		Logger:  slog.New(slog.NewJSONHandler(io.Discard, nil)),
		OpenAPI: api.Spec, Demo: web.Demo(),
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

type apiResp struct {
	status int
	header http.Header
	body   map[string]any
	raw    []byte
}

func call(t *testing.T, method, url string, headers map[string]string, body any) apiResp {
	t.Helper()
	var rd io.Reader
	if body != nil {
		if s, ok := body.(string); ok {
			rd = strings.NewReader(s)
		} else {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
	}
	req, _ := http.NewRequest(method, url, rd)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := apiResp{status: res.StatusCode, header: res.Header, raw: raw}
	_ = json.Unmarshal(raw, &out.body)
	return out
}

func (f fixture) bookingBody(vehicle int, svc, start string) map[string]string {
	return map[string]string{"customerId": f.customer, "vehicleId": f.vehicles[vehicle], "dealershipId": f.dealer, "serviceTypeId": svc, "start": start}
}

func TestHTTP_BookingLifecycle(t *testing.T) {
	ts := newHTTPServer(t)
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{""}, 2)
	key := map[string]string{"Idempotency-Key": uuid.NewString(), "X-Request-ID": "test-req-1"}
	body := f.bookingBody(0, svcOil, "2030-01-07T10:00:00Z")

	// Missing key → 400 (D13)
	if r := call(t, "POST", ts.URL+"/api/v1/appointments", nil, body); r.status != 400 || r.body["error"] != "IDEMPOTENCY_KEY_REQUIRED" {
		t.Fatalf("missing key: %d %s", r.status, r.raw)
	}
	// Created → 201 + Location + request ID echoed
	r := call(t, "POST", ts.URL+"/api/v1/appointments", key, body)
	if r.status != 201 || r.header.Get("Location") == "" || r.header.Get("X-Request-ID") != "test-req-1" {
		t.Fatalf("create: %d %v %s", r.status, r.header, r.raw)
	}
	id := r.body["id"].(string)
	win := r.body["window"].(map[string]any)
	if win["startLocal"] != "2030-01-07T10:00:00Z" || win["timezone"] != "Europe/London" {
		t.Fatalf("window: %v", win)
	}
	// Replay → 200, same id (D7)
	if r := call(t, "POST", ts.URL+"/api/v1/appointments", key, body); r.status != 200 || r.body["id"] != id {
		t.Fatalf("replay: %d %s", r.status, r.raw)
	}
	// Same key, different body → 422
	other := f.bookingBody(0, svcOil, "2030-01-07T14:00:00Z")
	if r := call(t, "POST", ts.URL+"/api/v1/appointments", key, other); r.status != 422 || r.body["error"] != "IDEMPOTENCY_KEY_REUSED" {
		t.Fatalf("key reuse: %d %s", r.status, r.raw)
	}
	// Slot taken → 409 with suggestions rendered as UTC + local (D6)
	r = call(t, "POST", ts.URL+"/api/v1/appointments", map[string]string{"Idempotency-Key": uuid.NewString()}, f.bookingBody(1, svcOil, "2030-01-07T10:00:00Z"))
	if r.status != 409 || r.body["error"] != "NO_AVAILABILITY" {
		t.Fatalf("conflict: %d %s", r.status, r.raw)
	}
	sugg := r.body["details"].(map[string]any)["suggestions"].([]any)
	if first := sugg[0].(map[string]any); first["utc"] != "2030-01-07T10:55:00Z" {
		t.Fatalf("suggestion: %v", first)
	}
	// GET
	if r := call(t, "GET", ts.URL+"/api/v1/appointments/"+id, nil, nil); r.status != 200 || r.body["status"] != "CONFIRMED" {
		t.Fatalf("get: %d %s", r.status, r.raw)
	}
	// Cancel with attribution (D15)
	r = call(t, "POST", ts.URL+"/api/v1/appointments/"+id+"/cancel", nil, map[string]any{"cancelledBy": "DEALERSHIP", "reason": "technician ill"})
	if r.status != 200 || r.body["status"] != "CANCELLED" || r.body["cancellation"].(map[string]any)["cancelledBy"] != "DEALERSHIP" {
		t.Fatalf("cancel: %d %s", r.status, r.raw)
	}
	// Day view includes the cancelled one when unfiltered, excludes it with status=CONFIRMED
	r = call(t, "GET", ts.URL+"/api/v1/dealerships/"+f.dealer+"/appointments?date=2030-01-07", nil, nil)
	if n := len(r.body["appointments"].([]any)); r.status != 200 || n != 1 {
		t.Fatalf("day view: %d %s", r.status, r.raw)
	}
	r = call(t, "GET", ts.URL+"/api/v1/dealerships/"+f.dealer+"/appointments?date=2030-01-07&status=CONFIRMED", nil, nil)
	if n := len(r.body["appointments"].([]any)); n != 0 {
		t.Fatalf("filtered day view: %s", r.raw)
	}
}

func TestHTTP_ValidationErrors(t *testing.T) {
	ts := newHTTPServer(t)
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{""}, 1)
	k := func() map[string]string { return map[string]string{"Idempotency-Key": uuid.NewString()} }
	post := func(body any) apiResp { return call(t, "POST", ts.URL+"/api/v1/appointments", k(), body) }

	cases := []struct {
		name   string
		resp   apiResp
		status int
		code   string
	}{
		{"time without offset", post(f.bookingBody(0, svcOil, "2030-01-07T10:00:00")), 400, "INVALID_REQUEST"},
		{"bad uuid", post(map[string]string{"customerId": "nope", "vehicleId": f.vehicles[0], "dealershipId": f.dealer, "serviceTypeId": svcOil, "start": "2030-01-07T10:00:00Z"}), 400, "INVALID_REQUEST"},
		{"missing field", post(map[string]string{"customerId": f.customer, "vehicleId": f.vehicles[0], "dealershipId": f.dealer, "serviceTypeId": svcOil}), 400, "INVALID_REQUEST"},
		{"unknown field", post(`{"customerId":"` + f.customer + `","extra":1}`), 400, "INVALID_REQUEST"},
		{"malformed json", post(`{`), 400, "INVALID_REQUEST"},
		{"unknown dealership", post(map[string]string{"customerId": f.customer, "vehicleId": f.vehicles[0], "dealershipId": uuid.NewString(), "serviceTypeId": svcOil, "start": "2030-01-07T10:00:00Z"}), 404, "NOT_FOUND"},
		{"outside hours", post(f.bookingBody(0, svcOil, "2030-01-07T11:30:00Z")), 422, "OUTSIDE_BOOKABLE_HOURS"},
		{"get bad id", call(t, "GET", ts.URL+"/api/v1/appointments/xyz", nil, nil), 400, "INVALID_REQUEST"},
		{"get unknown", call(t, "GET", ts.URL+"/api/v1/appointments/"+uuid.NewString(), nil, nil), 404, "NOT_FOUND"},
		{"cancel bad who", call(t, "POST", ts.URL+"/api/v1/appointments/"+uuid.NewString()+"/cancel", nil, map[string]string{"cancelledBy": "ROBOT"}), 400, "INVALID_REQUEST"},
		{"availability bad date", call(t, "GET", ts.URL+"/api/v1/dealerships/"+f.dealer+"/availability?serviceTypeId="+svcOil+"&date=07-01-2030", nil, nil), 400, "INVALID_REQUEST"},
		{"vehicles unknown customer", call(t, "GET", ts.URL+"/api/v1/customers/"+uuid.NewString()+"/vehicles", nil, nil), 404, "NOT_FOUND"},
	}
	for _, c := range cases {
		if c.resp.status != c.status || c.resp.body["error"] != c.code {
			t.Errorf("%s: got %d %v, want %d %s (%s)", c.name, c.resp.status, c.resp.body["error"], c.status, c.code, c.resp.raw)
		}
	}
}

func TestHTTP_AvailabilityAndReferenceData(t *testing.T) {
	ts := newHTTPServer(t)
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{""}, 1)

	r := call(t, "GET", ts.URL+"/api/v1/dealerships/"+f.dealer+"/availability?serviceTypeId="+svcOil+"&date=2030-01-07", nil, nil)
	ranges := r.body["ranges"].([]any)
	if r.status != 200 || len(ranges) != 2 {
		t.Fatalf("availability: %d %s", r.status, r.raw)
	}
	morning := ranges[0].(map[string]any)
	// Oil = 45 min; morning segment 08:30-12:00 → starts 08:30 to 11:15 inclusive.
	if morning["earliestStart"] != "2030-01-07T08:30:00Z" || morning["latestStart"] != "2030-01-07T11:15:00Z" {
		t.Fatalf("morning range: %v", morning)
	}

	r = call(t, "GET", ts.URL+"/api/v1/dealerships", nil, nil)
	var list []map[string]any
	_ = json.Unmarshal(r.raw, &list)
	if r.status != 200 || len(list) < 4 {
		t.Fatalf("dealerships: %s", r.raw)
	}
	r = call(t, "GET", ts.URL+"/api/v1/dealerships/d0000000-0000-0000-0000-000000000001/service-types", nil, nil)
	if r.status != 200 || !strings.Contains(string(r.raw), "EV_BATTERY_CHECK") {
		t.Fatalf("service types: %s", r.raw)
	}
	r = call(t, "GET", ts.URL+"/api/v1/customers/cc000000-0000-0000-0000-000000000001/vehicles", nil, nil)
	if r.status != 200 || !strings.Contains(string(r.raw), "Golf") {
		t.Fatalf("vehicles: %s", r.raw)
	}
}

func TestHTTP_OpsEndpointsAndMetrics(t *testing.T) {
	ts := newHTTPServer(t)
	f := newFixture(t, [][]string{{"GENERAL"}}, []string{""}, 1)
	call(t, "POST", ts.URL+"/api/v1/appointments", map[string]string{"Idempotency-Key": uuid.NewString()}, f.bookingBody(0, svcOil, "2030-01-07T10:00:00Z"))
	call(t, "POST", ts.URL+"/api/v1/appointments", map[string]string{"Idempotency-Key": uuid.NewString()}, f.bookingBody(0, svcOil, "2030-01-07T11:30:00Z"))

	for _, p := range []string{"/healthz", "/readyz", "/docs", "/openapi.yaml", "/demo/"} {
		if r := call(t, "GET", ts.URL+p, nil, nil); r.status != 200 {
			t.Errorf("%s: %d", p, r.status)
		}
	}
	m := string(call(t, "GET", ts.URL+"/metrics", nil, nil).raw)
	for _, want := range []string{
		`booking_requests_total{dealership="` + f.dealer + `",reason="created",result="success"} 1`,
		`booking_requests_total{dealership="` + f.dealer + `",reason="OUTSIDE_BOOKABLE_HOURS",result="rejected"} 1`,
		`http_requests_total{method="POST",route="POST /api/v1/appointments",status="201"} 1`,
		`booking_candidates_count{resource="technician"}`,
		`db_pool_max_conns`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}

// Span names, metric labels and log routes use the route pattern, never the raw path: an ID
// in a span name breaks grouping in the tracing backend. Found in code review.
func TestHTTP_SpanAndRouteUsePattern(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	ts := newHTTPServer(t)
	call(t, "GET", ts.URL+"/api/v1/appointments/"+uuid.NewString(), nil, nil)
	call(t, "GET", ts.URL+"/no/such/route", nil, nil)

	var names []string
	for _, s := range rec.Ended() {
		names = append(names, s.Name())
	}
	want := []string{"GET /api/v1/appointments/{id}", "GET"}
	if strings.Join(names, "|") != strings.Join(want, "|") {
		t.Fatalf("span names = %q, want %q", names, want)
	}
	m := string(call(t, "GET", ts.URL+"/metrics", nil, nil).raw)
	for _, w := range []string{`route="GET /api/v1/appointments/{id}",status="404"`, `route="unmatched",status="404"`} {
		if !strings.Contains(m, w) {
			t.Errorf("metrics missing %s", w)
		}
	}
}
