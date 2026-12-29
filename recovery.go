// Copyright (c) 2026 VH & Co BV. Licensed under the Apache License, Version 2.0. See LICENSE for details.

package main

import "fmt"

// restartResult is what a failed restart of the API means for a Kubernetes run. After a webhook
// signing key was recovered it fails the run: the API may be running without that key or with an
// older one. The key is stored by then, so the container that Kubernetes starts next only has the
// restart left to do. In every other run the API works on with what it has, and the warning that
// credential rollout printed is enough.
func restartResult(recovered bool, err error) error {
	if !recovered || err == nil {
		return nil
	}
	return fmt.Errorf("recovering a webhook signing key failed: the key is stored, but the API was not restarted and may refuse the webhook until it is: %w", err)
}
