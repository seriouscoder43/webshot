// replayprobe is shipped only as a development test image.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/seriouscoder43/webshot/internal/capture"
	"github.com/seriouscoder43/webshot/internal/config"
	"github.com/seriouscoder43/webshot/internal/crawler"
)

func main() {
	address := flag.String("url", "", "Webshot replay page URL")
	web := flag.String("web-ip", "", "webshotd Service IP")
	objects := flag.String("s3-ip", "", "SeaweedFS S3 Service IP")
	ca := flag.String("ca", "/trust/egress-ca.crt", "egressd CA certificate for Chromium")
	flag.Parse()

	if err := capture.CheckIsolation(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	ctx, stop := context.WithTimeout(context.Background(), 60*time.Second)
	defer stop()

	// Wait for the captured document in the replay iframe before reading
	// its text and HTML for the test.
	expression := `(() => {
 const root=document.querySelector("replay-app-main");
 const item=root?.shadowRoot?.querySelector("wr-item");
 const replay=item?.shadowRoot?.querySelector("wr-coll-replay");
 const frame=replay?.shadowRoot?.querySelector("iframe");
 const doc=frame?.contentDocument;
 return frame?.src.includes("/vendor/replaywebpage/w/") && doc?.readyState === "complete" && !!doc.body && {text:doc.body.innerText,html:doc.documentElement.outerHTML};
 })()`
	value, err := crawler.ProbeReplay(
		ctx,
		config.Defaults(),
		*address,
		expression,
		*web,
		*objects,
		*ca,
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Println(string(value))
}
