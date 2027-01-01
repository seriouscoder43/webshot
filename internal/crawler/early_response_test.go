package crawler

import (
	"testing"

	"github.com/seriouscoder43/webshot/internal/capture"
)

func TestResponseBeforeNetworkRequest(t *testing.T) {
	out, _, err := collectPolicyEvents(t,
		cdpEvent("Network.requestWillBeSent", `{"requestId":"m","frameId":"root","loaderId":"main","type":"Document","request":{"url":"https://example.com/","method":"GET"}}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"main","networkId":"m","responseStatusCode":200,"request":{"url":"https://example.com/"}}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"m"}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"a","networkId":"1","request":{"url":"https://example.com//site.css","method":"GET"}}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"a","networkId":"1","responseStatusCode":200,"request":{"url":"https://example.com//site.css","method":"GET"}}`),
		cdpEvent("Network.requestWillBeSent", `{"requestId":"1","type":"Stylesheet","request":{"url":"https://example.com//site.css","method":"GET"}}`),
		cdpEvent("Network.responseReceived", `{"requestId":"1","response":{"status":200,"headers":{"Content-Type":"text/css"}}}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"1"}`),
		cdpEvent("Page.lifecycleEvent", `{"frameId":"root","loaderId":"main","name":"load"}`),
		cdpEvent("Runtime.bindingCalled", `{"name":"webshotProgress","executionContextId":7,"payload":"scrolled"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Resources) != 1 {
		t.Fatalf("got %d resources, want one", len(out.Resources))
	}
	r := out.Resources[0]
	if r.URL != "https://example.com/site.css" || string(r.Body) != "from the site" ||
		r.ResourceType != "Stylesheet" || r.Headers["content-type"] != "text/css" {
		t.Fatalf("incorrect response: %+v", r)
	}
}

func TestMissingResponseStillFails(t *testing.T) {
	_, _, err := collectPolicyEvents(t,
		cdpEvent("Fetch.requestPaused", `{"requestId":"a","networkId":"1","request":{"url":"https://example.com/site.css","method":"GET"}}`),
		cdpEvent("Network.requestWillBeSent", `{"requestId":"1","type":"Stylesheet","request":{"url":"https://example.com/site.css","method":"GET"}}`),
		cdpEvent("Network.responseReceived", `{"requestId":"1","response":{"status":200}}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"1"}`),
	)
	if code, _ := capture.PublicFailure(err); code != "body_missing" {
		t.Fatalf("got %v, want body_missing", err)
	}
}

func TestEarlyRedirectChain(t *testing.T) {
	// Both hops share a Network ID. The first request returns to the
	// same URL after setting a cookie.
	out, _, err := collectPolicyEvents(t,
		cdpEvent("Fetch.requestPaused", `{"requestId":"a","networkId":"m","request":{"url":"https://example.com/","method":"GET"}}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"a","networkId":"m","responseStatusCode":302,"request":{"url":"https://example.com/"}}`),
		cdpEvent("Network.requestWillBeSent", `{"requestId":"m","frameId":"root","loaderId":"main","type":"Document","request":{"url":"https://example.com/","method":"GET"}}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"b","networkId":"m","request":{"url":"https://example.com/","method":"GET"}}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"b","networkId":"m","responseStatusCode":302,"request":{"url":"https://example.com/"}}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"c","networkId":"m","request":{"url":"https://example.com//end","method":"GET"}}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"c","networkId":"m","responseStatusCode":200,"request":{"url":"https://example.com//end"}}`),
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"m","frameId":"root","loaderId":"main","type":"Document",
			"redirectResponse":{"status":302},"request":{"url":"https://example.com/","method":"GET"}
		}`),
		cdpEvent("Network.requestWillBeSent", `{
			"requestId":"m","frameId":"root","loaderId":"main","type":"Document",
			"redirectResponse":{"status":302},"request":{"url":"https://example.com//end","method":"GET"}
		}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"m"}`),
		cdpEvent("Page.lifecycleEvent", `{"frameId":"root","loaderId":"main","name":"load"}`),
		cdpEvent("Runtime.bindingCalled", `{"name":"webshotProgress","executionContextId":7,"payload":"scrolled"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Redirects) != 2 || out.Redirects[1].URL != "https://example.com/" ||
		len(out.Redirects[1].Body) != 0 || out.Main.URL != "https://example.com/end" ||
		string(out.Main.Body) != "from the site" {
		t.Fatalf("incorrect redirect chain: %+v", out)
	}
}

func TestEarlyBackgroundResponses(t *testing.T) {
	out, _, err := collectPolicyEvents(t,
		cdpEvent("Network.requestWillBeSent", `{"requestId":"m","frameId":"root","loaderId":"main","type":"Document","request":{"url":"https://example.com/","method":"GET"}}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"main","networkId":"m","responseStatusCode":200,"request":{"url":"https://example.com/"}}`),
		cdpEvent("Network.loadingFinished", `{"requestId":"m"}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"s","networkId":"s","request":{"url":"https://example.com/events","method":"GET"}}`),
		cdpEvent("Fetch.requestPaused", `{
			"requestId":"s","networkId":"s","responseStatusCode":200,
			"responseHeaders":[{"name":"Content-Type","value":"text/event-stream"}],
			"request":{"url":"https://example.com/events"}
		}`),
		cdpEvent("Network.requestWillBeSent", `{"requestId":"s","type":"Fetch","request":{"url":"https://example.com/events","method":"GET"}}`),
		// The page never reads the first poll. Its body is ready even without
		// loadingFinished, and a repeated poll must not delay completion.
		cdpEvent("Fetch.requestPaused", `{"requestId":"a","networkId":"1","request":{"url":"https://example.com/poll","method":"GET"}}`),
		cdpEvent("Fetch.requestPaused", `{"requestId":"a","networkId":"1","responseStatusCode":200,"request":{"url":"https://example.com/poll"}}`),
		cdpEvent("Network.requestWillBeSent", `{"requestId":"1","type":"XHR","request":{"url":"https://example.com/poll","method":"GET"}}`),
		cdpEvent("Network.requestWillBeSent", `{"requestId":"2","type":"XHR","request":{"url":"https://example.com/poll","method":"GET"}}`),
		cdpEvent("Page.lifecycleEvent", `{"frameId":"root","loaderId":"main","name":"load"}`),
		cdpEvent("Runtime.bindingCalled", `{"name":"webshotProgress","executionContextId":7,"payload":"scrolled"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Resources) != 1 || out.Resources[0].URL != "https://example.com/poll" ||
		string(out.Resources[0].Body) != "from the site" {
		t.Fatalf("unexpected background responses: %+v", out.Resources)
	}
}
