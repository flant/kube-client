package client

import (
	"fmt"
	"log/slog"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	internalcbor "github.com/flant/kube-client/internal/cbor"
)

// WithCBOR controls automatic CBOR negotiation for the dynamic client.
// It is on by default.
//
// The dynamic client starts with JSON. On its first request it checks for
// CBOR in the background using up to two SelfSubjectReviews. If the API
// server supports it, later requests accept CBOR responses and may also send
// create and update bodies in CBOR. Typed clients keep using protobuf.
//
// Failed checks time out after 5 seconds and retry with backoff from 10
// seconds up to 5 minutes. Servers with partial or no support are checked
// again after 5 minutes so the client can switch after a cluster upgrade.
// Checks only run while the dynamic client is being used.
//
// If the API server rejects a CBOR body with 415 or a recognized CBOR
// decoder limit error, the request is sent again in JSON. A 415, or a
// successful JSON retry following a decoder limit error, puts that API
// group and version on JSON for writes for 5 minutes. One write tries CBOR
// when the cooldown expires.
//
// CBOR works with client-go v0.32 and later and does not use the process-wide
// CBOR feature gates of client-go, so other clients in the process are not
// affected. WithAcceptOnlyJSONContentType turns CBOR off as well.
func (c *Client) WithCBOR(enabled bool) {
	c.cborDisabled = !enabled
}

// newDynamicClient creates the dynamic client: a CBOR one if the API server
// supports CBOR, a JSON one otherwise.
func (c *Client) newDynamicClient(config *rest.Config) (dynamic.Interface, error) {
	if c.cborDisabled || c.acceptOnlyJSONContentType {
		jsonClient, err := internalcbor.NewJSONClient(config)
		if err != nil {
			return nil, fmt.Errorf("create JSON dynamic client: %w", err)
		}

		return jsonClient, nil
	}

	cborClient, err := internalcbor.NewClient(config)
	if err != nil {
		return nil, fmt.Errorf("create CBOR dynamic client: %w", err)
	}

	cborClient.ProbeOnUse(c.logCBORSupport)

	return cborClient, nil
}

// logCBORSupport logs what the API server answered about CBOR.
func (c *Client) logCBORSupport(support internalcbor.Support, err error) {
	switch {
	case err != nil:
		c.logger.Debug("could not check whether the API server supports CBOR", slog.String("error", err.Error()))
	case support == internalcbor.ResponsesAndRequests:
		c.logger.Info("the dynamic client uses CBOR")
	case support == internalcbor.Responses:
		c.logger.Info("the dynamic client receives CBOR and sends JSON: the API server rejects large CBOR bodies, as servers before v1.36 do")
	default:
		c.logger.Debug("the API server does not support CBOR, the dynamic client uses JSON")
	}
}
