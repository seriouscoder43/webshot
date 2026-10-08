package browser

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// A pod can start while IPv6 duplicate-address detection is still in progress.
// Launching Chromium then races its first requests against an address change,
// which aborts those requests with ERR_NETWORK_CHANGED, including IPv4 traffic.
func waitForNetwork(ctx context.Context, path string) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read pod address state: %w", err)
		}

		ready := true

		for line := range strings.Lines(string(data)) {
			fields := strings.Fields(line)
			if len(fields) != 6 {
				return fmt.Errorf("invalid pod address state")
			}

			flags, err := strconv.ParseUint(fields[4], 16, 32)
			if err != nil {
				return fmt.Errorf("invalid pod address flags: %w", err)
			}

			if flags&0x08 != 0 { // IFA_F_DADFAILED
				return fmt.Errorf("pod address initialization failed")
			}

			if flags&0x40 != 0 { // IFA_F_TENTATIVE
				ready = false
			}
		}

		if ready {
			return ctx.Err()
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
