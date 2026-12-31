package crawler

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/seriouscoder43/webshot/internal/archive"
	"github.com/seriouscoder43/webshot/internal/browser"
	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/link"
	"go.opentelemetry.io/otel/trace/noop"
)

type fetchCommand struct {
	URL               string `json:"url"`
	method            string
	RequestID         string `json:"requestId"`
	ResponseCode      int    `json:"responseCode"`
	ErrorReason       string `json:"errorReason"`
	InterceptResponse bool   `json:"interceptResponse"`
}

func cdpEvent(method, params string) message {
	return message{
		Session: "tab",
		Method:  method,
		Params:  jsontext.Value(params),
	}
}

// Drive the collector with ordered Fetch and Network events and record the
// commands that resume each request.
func collectPolicyEvents(
	t *testing.T,
	events ...message,
) (archive.Exchange, []fetchCommand, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var commands []fetchCommand
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()

		write := func(m message) error {
			data, err := json.Marshal(m)
			if err != nil {
				return err
			}

			return conn.Write(ctx, websocket.MessageText, data)
		}

		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}

			var m message
			if err := json.Unmarshal(data, &m); err != nil {
				t.Error(err)
				return
			}

			result := "{}"
			switch m.Method {
			case "Target.createTarget":
				result = `{"targetId":"page"}`
			case "Target.attachToTarget":
				result = `{"sessionId":"tab"}`
			case "Page.getFrameTree":
				result = `{"frameTree":{"frame":{"id":"root"}}}`
			case "Page.createIsolatedWorld":
				result = `{"executionContextId":7}`
			case "Page.navigate":
				result = `{"frameId":"root"}`
			case "Runtime.evaluate":
				result = `{"result":{"type":"string","value":"title"}}`
			case "Fetch.getResponseBody":
				result = `{"body":"from the site"}`
			case "Fetch.continueRequest", "Fetch.fulfillRequest", "Fetch.failRequest":
				// Reject extra fields, including any synthetic body or headers.
				command := fetchCommand{method: m.Method}
				if err := json.Unmarshal(m.Params, &command, json.RejectUnknownMembers(true)); err != nil {
					t.Error(err)
					return
				}
				commands = append(commands, command)
			}

			if err := write(message{ID: m.ID, Result: jsontext.Value(result)}); err != nil {
				t.Error(err)
				return
			}

			if m.Method == "Page.navigate" {
				for _, event := range events {
					if err := write(event); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}
	}))
	defer server.Close()

	client, err := dialCDPTCP(
		ctx,
		"ws"+strings.TrimPrefix(server.URL, "http"),
		65536,
		time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}

	c := config.Defaults()
	p := &proxy{
		config: c,
		policy: policyFunc(func(_ context.Context, l link.Link, _ bool) (string, error) {
			switch l.Prefix() {
			case "com.example/denied":
				return "link matches a denylist rule", nil
			case "com.example/error":
				return "", context.DeadlineExceeded
			}
			return "", nil
		}),
	}
	r := collection{Runner: &Runner{
		Config: c,
		Tracer: noop.NewTracerProvider().Tracer("test"),
		Token:  "token",
	}}
	out, err := r.collect(ctx, client, p, "https://example.com/", browser.Startup{})
	client.Close()
	<-done

	return out, commands, err
}

func TestSubresourcePolicy(t *testing.T) {
	out, commands, err := collectPolicyEvents(
		t,
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"m", "frameId":"root", "loaderId":"main", "type":"Document",
			"request":{"url":"https://example.com/", "method":"GET"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"main", "networkId":"m", "responseStatusCode":200,
			"request":{"url":"https://example.com/"}
		}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"m"}`),

		// Network may announce a request after Fetch has already rejected it.
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"deny", "networkId":"d", "request":{"url":"https://example.com//denied"}
		}`),
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"d", "request":{"url":"https://example.com/denied", "method":"GET"}
		}`),
		cdpEvent("Network.responseReceived", `{"requestId":"d","response":{"status":403}}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"d"}`),

		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"e", "request":{"url":"https://example.com/error", "method":"GET"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"fail", "networkId":"e", "request":{"url":"https://example.com/error"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"fail", "networkId":"e", "responseErrorReason":"Failed",
			"request":{"url":"https://example.com/error"}
		}`),
		cdpEvent("Network.loadingFailed", `{"requestId":"e","errorText":"net::ERR_FAILED"}`),

		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"r", "request":{"url":"https://example.com//real", "method":"GET"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"real", "networkId":"r", "request":{"url":"https://example.com//real"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"real", "networkId":"r", "responseStatusCode":403,
			"request":{"url":"https://example.com//real"}
		}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"r"}`),
		cdpEvent("Page.lifecycleEvent", `{"frameId":"root","loaderId":"main","name":"load"}`),
		cdpEvent("Runtime.bindingCalled", `{"name":"webshotProgress","executionContextId":7,"payload":"scrolled"}`),
	)
	if err != nil {
		t.Fatal(err)
	}

	want := []fetchCommand{
		{method: "Fetch.continueRequest", RequestID: "main"},
		{method: "Fetch.fulfillRequest", RequestID: "deny", ResponseCode: 403},
		{method: "Fetch.failRequest", RequestID: "fail", ErrorReason: "Failed"},
		{method: "Fetch.continueRequest", RequestID: "fail"},
		{method: "Fetch.continueRequest", RequestID: "real", URL: "https://example.com/real", InterceptResponse: true},
		{method: "Fetch.continueRequest", RequestID: "real"},
	}
	if !slices.Equal(commands, want) {
		t.Fatalf("Fetch commands: got %+v, want %+v", commands, want)
	}

	if len(out.Resources) != 1 || out.Resources[0].URL != "https://example.com/real" ||
		out.Resources[0].Status != 403 || string(out.Resources[0].Body) != "from the site" {
		t.Fatalf("captured resources: %+v", out.Resources)
	}
}

func TestRedirectTargetBeforeNetworkEvent(t *testing.T) {
	// Chromium reuses the Network ID. Fetch can announce the next hop
	// while that ID still belongs to the preceding response.
	out, _, err := collectPolicyEvents(t,
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"m", "frameId":"root", "loaderId":"main", "type":"Document",
			"request":{"url":"https://example.com/", "method":"GET"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"hop", "networkId":"m",
			"request":{"url":"https://example.com/end//?q=//"}
		}`),
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"m", "frameId":"root", "loaderId":"main", "type":"Document",
			"redirectResponse":{"url":"https://example.com/","status":302},
			"request":{"url":"https://example.com/end//?q=//", "method":"GET"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"hop", "networkId":"m", "responseStatusCode":200,
			"request":{"url":"https://example.com/end//?q=//"}
		}`),
		cdpEvent("Network.responseReceived", `{
			"requestId":"m","response":{"url":"https://example.com/end//?q=//","status":200}
		}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"m"}`),
		cdpEvent("Page.lifecycleEvent", `{"frameId":"root","loaderId":"main","name":"load"}`),
		cdpEvent("Runtime.bindingCalled", `{"name":"webshotProgress","executionContextId":7,"payload":"scrolled"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Redirects) != 1 || out.Redirects[0].URL != "https://example.com/" ||
		out.Main.URL != "https://example.com/end/?q=//" {
		t.Fatalf("unexpected redirect chain: %+v", out)
	}
}

func TestCollectionWithBackgroundTraffic(t *testing.T) {
	out, _, err := collectPolicyEvents(t,
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"m","frameId":"root","loaderId":"main","type":"Document",
			"request":{"url":"https://example.com/","method":"GET"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"main","networkId":"m","responseStatusCode":200,"request":{"url":"https://example.com/"}
		}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"m"}`),
		// Neither the old document nor a child frame should start a scroll.
		cdpEvent("Page.lifecycleEvent", `{"frameId":"root","loaderId":"blank","name":"load"}`),
		cdpEvent("Page.lifecycleEvent", `{"frameId":"child","loaderId":"main","name":"load"}`),
		cdpEvent("Runtime.bindingCalled", `{"name":"webshotProgress","executionContextId":7,"payload":"failed"}`),
		cdpEvent("Page.lifecycleEvent", `{"frameId":"root","loaderId":"main","name":"load"}`),
		cdpEvent("Runtime.bindingCalled", `{"name":"webshotProgress","executionContextId":7,"payload":"scrolled"}`),
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"s","type":"Fetch","request":{"url":"https://example.com/events","method":"GET"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"stream","networkId":"s","responseStatusCode":200,
			"responseHeaders":[{"name":"content-type","value":"text/event-stream; charset=utf-8"}],
			"request":{"url":"https://example.com/events"}
		}`),
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"1","type":"XHR","request":{"url":"https://example.com/poll","method":"GET"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"poll","networkId":"1","responseStatusCode":200,"request":{"url":"https://example.com/poll"}
		}`),
		// The page never consumes the first response. Fetch has its body,
		// but loadingFinished has not arrived when polling resumes.
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"2","type":"XHR","request":{"url":"https://example.com/poll","method":"GET"}
		}`),
		message{Session: "child", Method: "Network.requestWillBeSent", Params: jsontext.Value(`{
			"requestId":"2","type":"Image","request":{"url":"https://example.com/frame.png","method":"GET"}
		}`)},
		cdpEvent("Target.detachedFromTarget", `{"sessionId":"child"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Resources) != 1 || out.Resources[0].URL != "https://example.com/poll" {
		t.Fatalf("unexpected archived resources: %+v", out.Resources)
	}
}

func TestFrameNavigationChangesSession(t *testing.T) {
	out, _, err := collectPolicyEvents(t,
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"m","frameId":"root","loaderId":"main","type":"Document",
			"request":{"url":"https://example.com/","method":"GET"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"main","networkId":"m","responseStatusCode":200,"request":{"url":"https://example.com/"}
		}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"m"}`),
		cdpEvent("Page.lifecycleEvent", `{"frameId":"root","loaderId":"main","name":"load"}`),
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"f","frameId":"child","type":"Document",
			"request":{"url":"https://example.org/frame","method":"GET"}
		}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"frame","networkId":"f","responseStatusCode":200,"request":{"url":"https://example.org/frame"}
		}`),
		cdpEvent("Target.attachedToTarget", `{
			"sessionId":"other","targetInfo":{"type":"iframe","targetId":"child"}
		}`),
		message{Session: "other", Method: "Network.responseReceived", Params: jsontext.Value(`{
			"requestId":"f","response":{"status":200,"headers":{"X-Frame":"received"}}
		}`)},
		message{Session: "other", Method: "Network.loadingFinished", Params: jsontext.Value(`{"requestId":"f"}`)},
		cdpEvent("Runtime.bindingCalled", `{"name":"webshotProgress","executionContextId":7,"payload":"scrolled"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Resources) != 1 || out.Resources[0].URL != "https://example.org/frame" ||
		out.Resources[0].Headers["x-frame"] != "received" {
		t.Fatalf("unexpected archived resources: %+v", out.Resources)
	}
}

func TestMainDocumentPolicy(t *testing.T) {
	for _, tc := range []struct {
		path, command, code string
	}{
		{"denied", "Fetch.fulfillRequest", "denylist"},
		{"error", "Fetch.failRequest", "timeout"},
	} {
		_, commands, err := collectPolicyEvents(t, cdpEvent("Fetch.requestPaused", `{
			"requestId":"main", "frameId":"root", "resourceType":"Document",
			"request":{"url":"https://example.com/`+tc.path+`"}
		}`))
		if len(commands) != 1 || commands[0].method != tc.command {
			t.Fatalf("%s: unexpected Fetch commands: %+v", tc.path, commands)
		}

		code, _ := capture.PublicFailure(err)
		if _, nav := errors.AsType[*navigationError](err); nav || code != tc.code {
			t.Fatalf("%s: unexpected navigation result: %v", tc.path, err)
		}
	}
}
