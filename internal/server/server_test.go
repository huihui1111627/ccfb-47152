package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shipdb/internal/engine"
)

func newTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	e := engine.NewEngine(engine.WithLockTimeout(5 * time.Second))
	s := New(e)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

func doJSON(t *testing.T, method, url string, body any) (int, map[string]any) {
	t.Helper()
	code, out := doJSONAny(t, method, url, body)
	m, _ := out.(map[string]any)
	return code, m
}

func doJSONAny(t *testing.T, method, url string, body any) (int, any) {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, url, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	var out any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func execSQL(t *testing.T, base, sessID, sql string) map[string]any {
	t.Helper()
	code, out := doJSON(t, "POST", base+"/api/sessions/"+sessID+"/exec", map[string]string{"sql": sql})
	if code != 200 {
		t.Fatalf("exec HTTP %d: %v", code, out)
	}
	if ok, _ := out["ok"].(bool); !ok {
		t.Fatalf("SQL 失败: %s -> %v (sql=%s)", out["code"], out["error"], sql)
	}
	return out
}

func TestIndexAndHealth(t *testing.T) {
	_, ts := newTestServer(t)
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	html := string(body)
	if resp.StatusCode != 200 || !strings.Contains(html, "ShipDB") || !strings.Contains(html, "锁等待图") {
		t.Fatalf("首页内容异常 status=%d len=%d", resp.StatusCode, len(html))
	}
	code, h := doJSON(t, "GET", ts.URL+"/api/health", nil)
	if code != 200 || h["ok"] != true {
		t.Fatalf("health 异常: %d %v", code, h)
	}
}

func TestSessionExecStateGraphCatalogBench(t *testing.T) {
	_, ts := newTestServer(t)
	_, st := doJSON(t, "POST", ts.URL+"/api/sessions", nil)
	id, _ := st["id"].(string)
	if id == "" {
		t.Fatalf("创建会话失败: %v", st)
	}

	execSQL(t, ts.URL, id, "CREATE TABLE web_t (id INTEGER PRIMARY KEY, name TEXT, flag TEXT)")
	execSQL(t, ts.URL, id, "CREATE INDEX idx_web_flag ON web_t(flag)")
	execSQL(t, ts.URL, id, "INSERT INTO web_t VALUES (1,'a','中国'),(2,'b','巴拿马')")
	execSQL(t, ts.URL, id, "BEGIN")
	execSQL(t, ts.URL, id, "SAVEPOINT sp1")
	execSQL(t, ts.URL, id, "DECLARE c1 SCROLL CURSOR FOR SELECT id,name FROM web_t ORDER BY id")
	execSQL(t, ts.URL, id, "OPEN c1")
	fr := execSQL(t, ts.URL, id, "FETCH NEXT FROM c1")
	cur, _ := fr["cursor"].(map[string]any)
	if cur["status"] != "row" || cur["row_number"] != float64(1) {
		t.Fatalf("游标状态异常: %v", cur)
	}

	code, state := doJSON(t, "GET", ts.URL+"/api/sessions/"+id, nil)
	if code != 200 {
		t.Fatal(state)
	}
	sps, _ := state["savepoints"].([]any)
	if len(sps) != 1 {
		t.Fatalf("保存点层次应为 1 层: %v", state["savepoints"])
	}
	curs, _ := state["cursors"].([]any)
	if len(curs) != 1 {
		t.Fatalf("应有 1 个游标: %v", state["cursors"])
	}

	code, catAny := doJSONAny(t, "GET", ts.URL+"/api/catalog", nil)
	if code != 200 {
		t.Fatalf("catalog HTTP %d", code)
	}
	tables, _ := catAny.([]any)
	if len(tables) != 1 {
		t.Fatalf("catalog 应有 1 表: %v", catAny)
	}

	code, g := doJSON(t, "GET", ts.URL+"/api/graph", nil)
	if code != 200 {
		t.Fatalf("graph 异常: %d %v", code, g)
	}
	if _, ok := g["sessions"].([]any); !ok {
		t.Fatalf("graph 应包含 sessions 数组: %v", g)
	}

	// Bench endpoint with tiny counts.
	code, bench := doJSON(t, "GET", ts.URL+"/api/bench/savepoints?counts=50,200", nil)
	if code != 200 {
		t.Fatalf("bench 失败: %d %v", code, bench)
	}
	points, _ := bench["points"].([]any)
	if len(points) != 2 {
		t.Fatalf("bench points: %v", bench)
	}

	execSQL(t, ts.URL, id, "ROLLBACK")
	code, _ = doJSON(t, "DELETE", ts.URL+"/api/sessions/"+id, nil)
	if code != 200 {
		t.Fatal("删除会话失败")
	}
}

// TestHTTPLockWaitRelease drives the exact requirement-2 scenario over HTTP:
// B's blocked UPDATE is in flight while the graph is polled, then A's
// ROLLBACK TO SAVEPOINT releases the post-savepoint lock and B completes.
func TestHTTPLockWaitRelease(t *testing.T) {
	_, ts := newTestServer(t)
	_, aSt := doJSON(t, "POST", ts.URL+"/api/sessions", nil)
	_, bSt := doJSON(t, "POST", ts.URL+"/api/sessions", nil)
	aID := aSt["id"].(string)
	bID := bSt["id"].(string)

	execSQL(t, ts.URL, aID, "CREATE TABLE http_lock (id INTEGER PRIMARY KEY, v INTEGER)")
	execSQL(t, ts.URL, aID, "INSERT INTO http_lock VALUES (1,0),(2,0)")
	execSQL(t, ts.URL, aID, "BEGIN")
	execSQL(t, ts.URL, aID, "UPDATE http_lock SET v=10 WHERE id=1")
	execSQL(t, ts.URL, aID, "SAVEPOINT sp")
	execSQL(t, ts.URL, aID, "DECLARE dc CURSOR FOR SELECT id FROM http_lock WHERE id=2 FOR UPDATE")
	execSQL(t, ts.URL, aID, "OPEN dc")
	execSQL(t, ts.URL, aID, "FETCH NEXT FROM dc")

	execSQL(t, ts.URL, bID, "BEGIN")
	bDone := make(chan map[string]any, 1)
	go func() {
		_, out := doJSON(t, "POST", ts.URL+"/api/sessions/"+bID+"/exec", map[string]string{
			"sql": "UPDATE http_lock SET v=20 WHERE id=2",
		})
		bDone <- out
	}()

	deadline := time.Now().Add(5 * time.Second)
	hasEdge := false
	for time.Now().Before(deadline) {
		_, g := doJSON(t, "GET", ts.URL+"/api/graph", nil)
		edges, _ := g["edges"].([]any)
		for _, e := range edges {
			em := e.(map[string]any)
			if em["resource"] == "http_lock:2" && em["waiter_session"] == bID && em["holder_session"] == aID {
				hasEdge = true
			}
		}
		if hasEdge {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !hasEdge {
		t.Fatal("HTTP 轮询未发现 B->A 锁等待边")
	}

	execSQL(t, ts.URL, aID, "ROLLBACK TO SAVEPOINT sp")
	select {
	case out := <-bDone:
		if ok, _ := out["ok"].(bool); !ok {
			t.Fatalf("B 应在锁释放后成功: %v", out)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("B 的 HTTP 请求在 A 回退保存点后仍未返回")
	}
	execSQL(t, ts.URL, bID, "COMMIT")
	execSQL(t, ts.URL, aID, "COMMIT")

	_, cat := doJSON(t, "POST", ts.URL+"/api/sessions/"+aID+"/exec", map[string]string{
		"sql": "SELECT v FROM http_lock WHERE id=2",
	})
	rows, _ := cat["rows"].([]any)
	first, _ := rows[0].([]any)
	if first[0] != float64(20) {
		t.Fatalf("http_lock id=2 应为 20, got %v", first[0])
	}
}

func TestExecBadSessionAndParse(t *testing.T) {
	_, ts := newTestServer(t)
	code, out := doJSON(t, "POST", ts.URL+"/api/sessions/nope/exec", map[string]string{"sql": "SELECT 1"})
	if code != 404 {
		t.Fatalf("不存在会话应 404, got %d", code)
	}
	_, st := doJSON(t, "POST", ts.URL+"/api/sessions", nil)
	id := st["id"].(string)
	code, out = doJSON(t, "POST", ts.URL+"/api/sessions/"+id+"/exec", map[string]string{"sql": "SELECT FROM"})
	if code != 200 {
		t.Fatalf("执行接口始终返回 200 并在 body 给错误码: %d", code)
	}
	if out["ok"] != false || out["code"] != engine.ErrParse {
		t.Fatalf("解析错误应返回 PARSE_ERROR: %v", out)
	}
}
