package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/shopspring/decimal"
)

type ibcHop struct {
	Port    string `json:"port_id"`
	Channel string `json:"channel_id"`
}

// nobleUSDCRoutes are the two ways Circle's USDC on Noble reaches the Hub that
// the API prices at one dollar when the oracle has no price: straight from Noble,
// and through Elys, whose channel-2 leads to Noble's channel-117 (chain
// registry, _IBC/elys-noble.json). first is the chain our node must name behind
// the Hub's own channel.
var nobleUSDCRoutes = []struct {
	path  string
	first string
}{
	{"transfer/channel-536", "noble-1"},
	{"transfer/channel-1266/transfer/channel-2", "elys-1"},
}

const (
	nobleUSDCBase = "uusdc"
	// nobleUSDCDirect is the voucher of the direct route, whose market price
	// the oracle carries.
	nobleUSDCDirect = "ibc/F663521BF1836B00F5F177680F74BFB9A8B5654A694D0D2BC249E03CF2509013"
)

// pegTolerance is the furthest USDC's market price may sit from a dollar on a
// day for the one dollar price to stand.
var pegTolerance = decimal.RequireFromString("0.005")

// pegProof decides from our node and the oracle whether denom on day was a
// dollar: the voucher must trace to Noble's uusdc over a known route, and the
// oracle's market price of the same coin that day must be within pegTolerance
// of a dollar. A nil error is the proof; the error otherwise names what failed.
func pegProof(denom, day string, trace func(denom string) (string, []ibcHop, error), clientChain func(h ibcHop) (string, error), oracle func(denom, day string) (oracleAnswer, error)) error {
	base, hops, err := trace(denom)
	if err != nil {
		return fmt.Errorf("trace: %w", err)
	}
	parts := make([]string, 0, 2*len(hops))
	for _, h := range hops {
		parts = append(parts, h.Port, h.Channel)
	}
	path := strings.Join(parts, "/")
	sum := sha256.Sum256([]byte(path + "/" + base))
	if denom != "ibc/"+strings.ToUpper(hex.EncodeToString(sum[:])) {
		return errors.New("trace does not hash to the denom")
	}
	if base != nobleUSDCBase {
		return errors.New("not uusdc")
	}
	first := ""
	for _, r := range nobleUSDCRoutes {
		if r.path == path {
			first = r.first
		}
	}
	if first == "" {
		return errors.New("not a known Noble route")
	}
	chain, err := clientChain(hops[0])
	if err != nil {
		return fmt.Errorf("channel: %w", err)
	}
	if chain != first {
		return errors.New("channel leads to another chain")
	}
	a, err := oracle(nobleUSDCDirect, day)
	if err != nil {
		return fmt.Errorf("market price: %w", err)
	}
	if !a.Found || a.Date != day {
		return errors.New("no market price of USDC that day")
	}
	if decimal.NewFromFloat(a.USD).Sub(decimal.NewFromInt(1)).Abs().GreaterThan(pegTolerance) {
		return errors.New("USDC was off its peg that day")
	}
	return nil
}

func (r *runner) ibcTrace(denom string) (string, []ibcHop, error) {
	hash, ok := strings.CutPrefix(denom, "ibc/")
	if !ok {
		return "", nil, errors.New("not an IBC voucher")
	}
	var body struct {
		Denom struct {
			Base  string   `json:"base"`
			Trace []ibcHop `json:"trace"`
		} `json:"denom"`
	}
	r.req.Node++
	if err := r.getJSON(r.node, "/ibc/apps/transfer/v1/denoms/"+url.PathEscape(hash), 0, &body); err != nil {
		return "", nil, err
	}
	if len(body.Denom.Trace) == 0 {
		return "", nil, errors.New("no trace")
	}
	return body.Denom.Base, body.Denom.Trace, nil
}

// clientChain is the chain id of the light client behind one Hub channel.
func (r *runner) clientChain(h ibcHop) (string, error) {
	var body struct {
		State struct {
			Client struct {
				ChainID string `json:"chain_id"`
			} `json:"client_state"`
		} `json:"identified_client_state"`
	}
	r.req.Node++
	p := "/ibc/core/channel/v1/channels/" + url.PathEscape(h.Channel) + "/ports/" + url.PathEscape(h.Port) + "/client_state"
	if err := r.getJSON(r.node, p, 0, &body); err != nil {
		return "", err
	}
	return body.State.Client.ChainID, nil
}

// peg is pegProof against the live node and oracle, remembered per day.
func (r *runner) peg(denom, day string) error {
	key := denom + "@" + day
	if err, ok := r.pegCache[key]; ok {
		return err
	}
	err := pegProof(denom, day, r.ibcTrace, r.clientChain, r.price)
	if r.pegCache == nil {
		r.pegCache = map[string]error{}
	}
	r.pegCache[key] = err
	return err
}
