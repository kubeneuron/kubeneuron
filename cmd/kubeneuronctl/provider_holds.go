// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"net/http"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
)

// providerHoldLines says, one line for each kind of hold, how many incidents
// wait because their cloud provider does not let KubeNeuron take the node out
// of service, why, and what to do; "" when none waits, and when the
// controller is from a release that does not report it.
func providerHoldLines(c *client) string {
	var info httpapi.ProviderHoldsInfo
	if err := c.do("GET", httpapi.ProviderHoldsPath, nil, &info); err != nil {
		var response *responseError
		if errors.As(err, &response) && response.code == http.StatusNotFound {
			return ""
		}
		return "incidents waiting for the cloud provider unknown: " + err.Error() + "\n"
	}
	lines := ""
	for _, hold := range info.Holds {
		lines += hold.Line + "\n"
	}
	return lines
}
