package domain

import (
	"math/big"
	"strings"
)

// ExposureTokenAmount is an amount of one token, in the token's own units
// ("0.1" ETH, not wei), the way transfers are stored.
type ExposureTokenAmount struct {
	// TokenAddress is the lowercase contract address. It is empty for the
	// chain's native asset.
	TokenAddress string `json:"tokenAddress,omitempty"`
	TokenSymbol  string `json:"tokenSymbol"`
	Amount       string `json:"amount"`
}

// TokenKey identifies the token: the contract address, or "native:<SYMBOL>"
// for the native asset. A symbol alone does not identify a token, since
// anyone can deploy one called USDT.
func (a ExposureTokenAmount) TokenKey() string {
	return exposureTokenKey(a.TokenAddress, a.TokenSymbol)
}

// CompareExposureAmounts compares two decimal amounts. The second value is
// false when either is not a non-negative decimal number.
func CompareExposureAmounts(left string, right string) (int, bool) {
	l, ok := parseExposureAmount(left)
	if !ok {
		return 0, false
	}
	r, ok := parseExposureAmount(right)
	if !ok {
		return 0, false
	}
	return l.Cmp(r), true
}

// exposureMaxFlow returns the most value that can have moved from source to
// sink over the given transfers, by any route: the maximum flow of the graph
// whose edges are the transfers and whose capacities are their amounts.
//
// One path cannot carry more than its smallest transfer. Several paths
// cannot together carry more than the transfers they share. Maximum flow is
// the number that respects both, and it is found here the way Edmonds and
// Karp described: take a shortest route that still has room, send as much as
// its tightest transfer allows, and repeat until no route has room.
//
// The result is an upper bound, not a measurement. Value loses its identity
// inside an address, so how much of what arrived really came from source
// cannot be known; what can be known is how much could have. The bound also
// ignores the order of the transfers, which can only make it larger.
//
// It returns nil when the bound cannot be stated as one number: a transfer
// on the way from source to sink has no readable amount or token, or the
// transfers on the way are in more than one token. Value can change token
// inside an address, and amounts of different tokens cannot be compared
// without prices.
func exposureMaxFlow(transfers []Transfer, source string, sink string) *ExposureTokenAmount {
	if source == "" || sink == "" || source == sink {
		return nil
	}

	outgoing := map[string][]int{}
	incoming := map[string][]int{}
	for index, transfer := range transfers {
		// A transfer into the source or out of the sink cannot be part of a
		// route from one to the other.
		if transfer.From == "" || transfer.To == "" || transfer.From == transfer.To ||
			transfer.To == source || transfer.From == sink {
			continue
		}
		outgoing[transfer.From] = append(outgoing[transfer.From], index)
		incoming[transfer.To] = append(incoming[transfer.To], index)
	}
	fromSource := exposureReachable(source, outgoing, func(index int) string { return transfers[index].To })
	toSink := exposureReachable(sink, incoming, func(index int) string { return transfers[index].From })

	// Only transfers that lie on some route from source to sink count: the
	// address at the sending end can be reached from source, and the one at
	// the receiving end can reach sink.
	var token ExposureTokenAmount
	tokenKey := ""
	residual := map[string]map[string]*big.Rat{}
	for from, indexes := range outgoing {
		if _, reached := fromSource[from]; !reached {
			continue
		}
		for _, index := range indexes {
			transfer := transfers[index]
			if _, reaches := toSink[transfer.To]; !reaches {
				continue
			}
			key := exposureTokenKey(transfer.TokenAddress, transfer.TokenSymbol)
			amount, ok := parseExposureAmount(transfer.Amount)
			if key == "" || !ok {
				return nil
			}
			if tokenKey == "" {
				tokenKey = key
				token = ExposureTokenAmount{
					TokenAddress: strings.ToLower(strings.TrimSpace(transfer.TokenAddress)),
					TokenSymbol:  strings.TrimSpace(transfer.TokenSymbol),
				}
			} else if key != tokenKey {
				return nil
			}
			capacity := exposureCapacity(residual, transfer.From, transfer.To)
			capacity.Add(capacity, amount)
		}
	}
	if tokenKey == "" {
		return nil
	}

	total := new(big.Rat)
	for {
		// Breadth first, so the route found is one with the fewest transfers.
		// That choice is what bounds the number of rounds.
		cameFrom := map[string]string{source: source}
		queue := []string{source}
		for len(queue) > 0 {
			if _, found := cameFrom[sink]; found {
				break
			}
			address := queue[0]
			queue = queue[1:]
			for next, room := range residual[address] {
				if _, visited := cameFrom[next]; visited || room.Sign() <= 0 {
					continue
				}
				cameFrom[next] = address
				queue = append(queue, next)
			}
		}
		if _, found := cameFrom[sink]; !found {
			break
		}

		var tightest *big.Rat
		for address := sink; address != source; address = cameFrom[address] {
			room := residual[cameFrom[address]][address]
			if tightest == nil || room.Cmp(tightest) < 0 {
				tightest = room
			}
		}
		sent := new(big.Rat).Set(tightest)
		for address := sink; address != source; address = cameFrom[address] {
			previous := cameFrom[address]
			forward := residual[previous][address]
			forward.Sub(forward, sent)
			// Room in the opposite direction lets a later route take back
			// part of what this one sent.
			backward := exposureCapacity(residual, address, previous)
			backward.Add(backward, sent)
		}
		total.Add(total, sent)
	}

	token.Amount = formatExposureAmount(total)
	return &token
}

// exposureReachable returns the addresses that can be reached from start by
// following the indexed transfers, start included.
func exposureReachable(start string, edges map[string][]int, far func(index int) string) map[string]struct{} {
	reached := map[string]struct{}{start: {}}
	queue := []string{start}
	for len(queue) > 0 {
		address := queue[0]
		queue = queue[1:]
		for _, index := range edges[address] {
			next := far(index)
			if _, seen := reached[next]; seen {
				continue
			}
			reached[next] = struct{}{}
			queue = append(queue, next)
		}
	}
	return reached
}

func exposureCapacity(residual map[string]map[string]*big.Rat, from string, to string) *big.Rat {
	if residual[from] == nil {
		residual[from] = map[string]*big.Rat{}
	}
	if residual[from][to] == nil {
		residual[from][to] = new(big.Rat)
	}
	return residual[from][to]
}

func exposureTokenKey(tokenAddress string, tokenSymbol string) string {
	if address := strings.ToLower(strings.TrimSpace(tokenAddress)); address != "" {
		return address
	}
	if symbol := strings.ToUpper(strings.TrimSpace(tokenSymbol)); symbol != "" {
		return "native:" + symbol
	}
	return ""
}

// parseExposureAmount reads a non-negative decimal such as "1.5" or "1e-05".
// A fraction ("1/3"), which big.Rat would also accept, is not an amount.
func parseExposureAmount(raw string) (*big.Rat, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Contains(trimmed, "/") {
		return nil, false
	}
	value, ok := new(big.Rat).SetString(trimmed)
	if !ok || value.Sign() < 0 {
		return nil, false
	}
	return value, true
}

// formatExposureAmount writes an amount as a plain decimal with at most 18
// fractional digits, the precision of the tokens this is used for.
func formatExposureAmount(value *big.Rat) string {
	if value.IsInt() {
		return value.Num().String()
	}
	text := strings.TrimRight(value.FloatString(18), "0")
	return strings.TrimSuffix(text, ".")
}
