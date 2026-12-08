package bsky

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
)

var pdsMu sync.Mutex

// resolvePDS returns the PDS endpoint of did from its DID document
// (did:plc via the PLC directory, did:web via /.well-known/did.json),
// cached for the life of the process. Finding 12: blobs come from the
// account's own PDS, not a fixed host.
func (c *Client) resolvePDS(ctx context.Context, did string) (string, error) {
	pdsMu.Lock()
	if p, ok := c.pdsCache[did]; ok {
		pdsMu.Unlock()
		return p, nil
	}
	pdsMu.Unlock()

	var u string
	switch {
	case strings.HasPrefix(did, "did:plc:"):
		plc := c.PLC
		if plc == "" {
			plc = "https://plc.directory"
		}
		u = plc + "/" + url.PathEscape(did)
	case strings.HasPrefix(did, "did:web:"):
		host := strings.TrimPrefix(did, "did:web:")
		if host == "" || strings.ContainsAny(host, ":/%") {
			return "", fmt.Errorf("unsupported did:web %q (only bare hostnames)", did)
		}
		u = "https://" + host + "/.well-known/did.json"
	default:
		return "", fmt.Errorf("unsupported DID method: %q", did)
	}
	var doc json.RawMessage
	if err := c.do(ctx, c.HTTP, "GET", u, "", nil, &doc); err != nil {
		return "", fmt.Errorf("DID document for %s: %w", did, err)
	}
	pds, err := pdsFromDoc(doc, did)
	if err != nil {
		return "", err
	}
	pdsMu.Lock()
	if c.pdsCache == nil {
		c.pdsCache = map[string]string{}
	}
	c.pdsCache[did] = pds
	pdsMu.Unlock()
	return pds, nil
}

// pdsFromDoc picks the #atproto_pds service of type
// AtprotoPersonalDataServer (atproto.com/specs/did).
func pdsFromDoc(raw json.RawMessage, did string) (string, error) {
	var doc struct {
		ID      string `json:"id"`
		Service []struct {
			ID              string `json:"id"`
			Type            string `json:"type"`
			ServiceEndpoint any    `json:"serviceEndpoint"`
		} `json:"service"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("DID document for %s: %w", did, err)
	}
	if doc.ID != did {
		return "", fmt.Errorf("DID document id %q does not match %s", doc.ID, did)
	}
	for _, s := range doc.Service {
		if (s.ID == "#atproto_pds" || s.ID == did+"#atproto_pds") && s.Type == "AtprotoPersonalDataServer" {
			ep, _ := s.ServiceEndpoint.(string)
			u, err := url.Parse(ep)
			if err != nil || u.Scheme != "https" || u.Host == "" {
				return "", fmt.Errorf("DID document for %s: bad PDS endpoint %q", did, ep)
			}
			return strings.TrimRight(ep, "/"), nil
		}
	}
	return "", errors.New("DID document for " + did + " has no #atproto_pds service")
}
