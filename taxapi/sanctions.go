package taxapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/DefiantLabs/cosmos-indexer/sanctions"
	"gorm.io/gorm"
)

// The sanctions screen (OPS-849) compares every wallet in a report with the
// crypto addresses on the official OFAC SDN, EU, UK and UN lists, directly
// and up to three transfers away. The taxsanctions CronJob downloads the
// lists every day, keeps each day's file, finds where indexed Cosmos Hub data
// meets a listed address and writes the result tables; the API only reads
// them. A match is a fact about an address on a public list, never an
// accusation, and the wording below keeps it that way.

// SanctionsDDL is what the database owner runs once (bare-metal
// cluster/apps/cosmos-tax-sanctions/sanctions.sql). It is additive.
const SanctionsDDL = `
CREATE TABLE IF NOT EXISTS tax_sanctions_files (
  sha256 text PRIMARY KEY,
  source text NOT NULL,
  bytes bigint NOT NULL,
  gz bytea NOT NULL,
  stored_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS tax_sanctions_list_days (
  day date NOT NULL,
  source text NOT NULL,
  sha256 text NOT NULL REFERENCES tax_sanctions_files (sha256),
  published date,
  entries integer NOT NULL,
  addresses integer NOT NULL,
  cross_check text NOT NULL DEFAULT '',
  fetched_at timestamptz NOT NULL,
  PRIMARY KEY (day, source)
);
CREATE TABLE IF NOT EXISTS tax_sanctions_addresses (
  source text NOT NULL,
  match_key text NOT NULL,
  address text NOT NULL,
  coin text NOT NULL,
  entity text NOT NULL,
  program text NOT NULL,
  listed_on date,
  first_seen date NOT NULL,
  last_seen date NOT NULL,
  last_sha256 text NOT NULL DEFAULT '',
  PRIMARY KEY (source, match_key)
);
CREATE TABLE IF NOT EXISTS tax_sanctions_scan (
  place text PRIMARY KEY,
  through bigint NOT NULL DEFAULT 0,
  target bigint NOT NULL DEFAULT 0,
  recheck bigint NOT NULL DEFAULT 0,
  recheck_done_at timestamptz NOT NULL DEFAULT now(),
  recheck_reason text NOT NULL DEFAULT '',
  exact_keys text NOT NULL DEFAULT '',
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS tax_sanctions_mentions (
  match_key text NOT NULL,
  place text NOT NULL,
  ref_id bigint NOT NULL,
  token text NOT NULL,
  PRIMARY KEY (match_key, place, ref_id)
);
CREATE INDEX IF NOT EXISTS tax_sanctions_mentions_ref ON tax_sanctions_mentions (place, ref_id);
CREATE TABLE IF NOT EXISTS tax_sanctions_exposure (
  wallet text NOT NULL,
  relation text NOT NULL,
  source text NOT NULL,
  match_key text NOT NULL,
  hops smallint NOT NULL,
  address text NOT NULL DEFAULT '',
  coin text NOT NULL DEFAULT '',
  entity text NOT NULL DEFAULT '',
  program text NOT NULL DEFAULT '',
  listed_on date,
  category text NOT NULL DEFAULT '',
  link_at timestamptz,
  link_tx text NOT NULL DEFAULT '',
  link_amount text NOT NULL DEFAULT '',
  link_denom text NOT NULL DEFAULT '',
  origin_at timestamptz,
  origin_tx text NOT NULL DEFAULT '',
  origin_place text NOT NULL DEFAULT '',
  path jsonb NOT NULL DEFAULT '[]',
  PRIMARY KEY (wallet, relation, source, match_key)
);
CREATE TABLE IF NOT EXISTS tax_sanctions_runs (
  id bigserial PRIMARY KEY,
  finished_at timestamptz NOT NULL,
  list_day date NOT NULL,
  indexed_through timestamptz,
  listed_keys integer NOT NULL,
  matched_keys integer NOT NULL,
  wallets integer NOT NULL,
  not_followed integer NOT NULL,
  capped boolean NOT NULL,
  lists jsonb NOT NULL DEFAULT '[]',
  note text NOT NULL DEFAULT ''
);
`

// Relations between a wallet and a listed address.
const (
	sanctionsListed   = "listed"   // the wallet itself is on a list
	sanctionsReceived = "received" // funds reached the wallet from a listed address
	sanctionsSent     = "sent"     // funds left the wallet toward a listed address
	sanctionsNamed    = "named"    // a memo or IBC routing instruction named a listed address
)

// sanctionsMaxHops is how far the screen follows transfers.
const sanctionsMaxHops = 3

// SanctionsMethodology is the method text the site and API docs show.
const SanctionsMethodology = `Sanctions screen. Every day we download the official sanctions lists that publish crypto addresses: the OFAC Specially Designated Nationals (SDN) List (SDN_ADVANCED.XML), the EU Consolidated Financial Sanctions List, the UK Sanctions List (FCDO) and the UN Security Council Consolidated List. Each day's file is kept with its SHA-256, so every result names the list version it used. OFAC publishes addresses in a structured field; the EU, UK and UN lists name them only in remarks, so we take a string from a remark only when the entry talks about crypto and the string passes its address checksum (base58check, bech32 or a 0x address). The community extraction of OFAC's addresses by 0xB10C is used only to cross-check our reading of the OFAC file. We do not use commercial screening data, OpenSanctions or explorer tags.

We then look for listed addresses in the indexed Cosmos Hub history (cosmoshub-1 to cosmoshub-4, the chains shown in reports): as a party to any recorded event, including IBC transfers to and from other chains (an Ethereum address reached through IBC Eureka, for example), and on cosmoshub-4 in transaction memos and in the routing instructions an IBC transfer carries. Chains whose accounts use Ethereum-style keys (Evmos, Injective, Cronos and others) show the same account under a bech32 prefix, so a bech32 counterparty on one of those chains whose 20 account bytes equal a listed 0x address counts as that address; a listed Cosmos address counts under any other Cosmos prefix with the same account bytes. A wallet is "1 transfer away" when it sent to or received from a listed address directly, and 2 or 3 transfers away when funds moved through one or two other Cosmos Hub wallets: we follow transfers of the same asset in later blocks (funds must arrive before they move on). An event that is not a payment between its two parties, such as an NFT sale, is shown but not followed. A memo is attributed to the wallet that signed it; routing instructions on a transfer a wallet received were written by the sender and are shown as such. We stop at exchanges, module and escrow accounts and very busy wallets, because funds pooled there cannot be traced to one sender. For each link we show the date, the transaction and whether it happened before, on or after the date the listed person or entity was designated; an address can be added to a designation later than that date.

A match is a fact about an address on a public list. It is not an accusation, a legal finding or a risk score, and a link 2 or 3 transfers away is usually innocent: busy wallets touch many others. The screen uses the lists as they stand on the day it runs; an address removed from a list is no longer screened. Until the first read of all memos and routing instructions finishes, a report says how far it has read.`

const sanctionsNotice = "A match is a fact about an address on a public sanctions list. It is not an accusation, a legal finding or a risk score. Links 2 or 3 transfers away are common and usually innocent."

// SanctionsListVersion is one list file a screen used.
type SanctionsListVersion struct {
	Source     string `json:"source"`
	Title      string `json:"title"`
	Day        string `json:"downloaded"`
	Published  string `json:"published,omitempty"`
	SHA256     string `json:"sha256"`
	Addresses  int    `json:"crypto_addresses"`
	CrossCheck string `json:"cross_check,omitempty"`
}

// SanctionsLinkStep is one transfer on the way between a listed address and a wallet.
type SanctionsLinkStep struct {
	From   string `json:"from"`
	To     string `json:"to"`
	At     string `json:"at"`
	TxHash string `json:"tx_hash"`
	Amount string `json:"amount,omitempty"`
	Denom  string `json:"denom,omitempty"`
}

// SanctionsMatch is one wallet's link to one listed address.
type SanctionsMatch struct {
	Wallet        string              `json:"wallet"`
	Relation      string              `json:"relation"`
	Hops          int                 `json:"transfers_away"`
	ListedAddress string              `json:"listed_address"`
	Coin          string              `json:"coin"`
	List          string              `json:"list"`
	ListTitle     string              `json:"list_title"`
	Entity        string              `json:"listed_name"`
	Program       string              `json:"program,omitempty"`
	ListedOn      string              `json:"listed_on,omitempty"`
	OriginAt      string              `json:"listed_address_activity_at,omitempty"`
	OriginTx      string              `json:"listed_address_tx,omitempty"`
	OriginPlace   string              `json:"found_in,omitempty"`
	RecordedAs    string              `json:"recorded_as,omitempty"`
	BeforeListing *bool               `json:"before_listing"`
	ListingTiming string              `json:"listing_timing,omitempty"`
	Path          []SanctionsLinkStep `json:"path,omitempty"`
	Statement     string              `json:"statement"`
}

// SanctionsScreen is the screen block on a report.
type SanctionsScreen struct {
	Status         string                 `json:"status"` // screened | unavailable
	Summary        string                 `json:"summary"`
	Notice         string                 `json:"notice"`
	MaxHops        int                    `json:"max_transfers_away"`
	ScreenedAt     string                 `json:"screened_at,omitempty"`
	IndexedThrough string                 `json:"indexed_through,omitempty"`
	Lists          []SanctionsListVersion `json:"lists"`
	Matches        []SanctionsMatch       `json:"matches"`
	Incomplete     []string               `json:"incomplete,omitempty"`
	Methodology    string                 `json:"methodology_url"`
}

const sanctionsMethodologyURL = "https://bryanlabs.net/tax/methodology#sanctions"

func sanctionsUnavailable(reason string) *SanctionsScreen {
	return &SanctionsScreen{
		Status: "unavailable", Summary: reason, Notice: sanctionsNotice, MaxHops: sanctionsMaxHops,
		Lists: []SanctionsListVersion{}, Matches: []SanctionsMatch{}, Methodology: sanctionsMethodologyURL,
	}
}

func listTitle(source string) string {
	if s, ok := sanctions.SourceByID(source); ok {
		return s.Title
	}
	return source
}

func shortListName(source string) string {
	switch source {
	case sanctions.SourceOFAC:
		return "the OFAC SDN List"
	case sanctions.SourceEU:
		return "the EU consolidated list"
	case sanctions.SourceUK:
		return "the UK Sanctions List"
	case sanctions.SourceUN:
		return "the UN consolidated list"
	}
	return source
}

func dayOf(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02")
}

// sanctionsEventNames are the plain names of recorded events that are not
// fund flows.
var sanctionsEventNames = map[string]string{
	"nft_sale": "NFT sale", "nft_transfer": "NFT transfer", "nft_mint": "NFT mint", "nft_burn": "NFT burn", "swap": "swap",
	"delegate": "delegation", "undelegate": "undelegation", "redelegate": "redelegation", "reward": "staking reward",
	"commission": "validator commission", "income": "income event", "expense": "expense event",
}

func sanctionsEventName(category string) string {
	if n, ok := sanctionsEventNames[category]; ok {
		return n
	}
	return strings.ReplaceAll(category, "_", " ") + " event"
}

// listingTiming compares a day with the listing day: before, on or after.
func listingTiming(day, listedOn string) string {
	switch {
	case day == "" || listedOn == "":
		return ""
	case day < listedOn:
		return "before"
	case day == listedOn:
		return "on"
	}
	return "after"
}

// sanctionsStatement words one match plainly.
func sanctionsStatement(m SanctionsMatch) string {
	list := shortListName(m.List)
	when := ""
	if m.ListedOn != "" {
		when = " (listed " + m.ListedOn + ")"
	}
	rel := m.ListingTiming
	if rel == "on" {
		rel = "on the listing date"
	} else if rel != "" {
		rel += " the listing date"
	}
	that := ""
	if rel != "" {
		that = " That was " + rel + "."
	}
	switch m.Relation {
	case sanctionsListed:
		return "This address is on " + list + when + "."
	case sanctionsNamed:
		switch m.OriginPlace {
		case "ibc_routing":
			return "On " + m.OriginAt + " the routing instructions of an IBC transfer sent by this wallet named an address on " + list + when + "." + that + " Naming an address does not by itself move funds."
		case "ibc_routing_received":
			return "On " + m.OriginAt + " an IBC transfer this wallet received carried routing instructions, written by its sender, that named an address on " + list + when + "." + that + " Naming an address does not by itself move funds."
		}
		return "On " + m.OriginAt + " a transaction memo sent by this wallet named an address on " + list + when + "." + that + " Naming an address does not by itself move funds."
	}
	if m.RecordedAs != "" && !sanctionsFundFlows[m.RecordedAs] {
		return "On " + m.OriginAt + " this wallet and an address on " + list + when + " were the two parties of a recorded " + sanctionsEventName(m.RecordedAs) + "." + that + " It is not a payment between them, so it is not followed further."
	}
	switch m.Relation {
	case sanctionsReceived:
		if m.Hops == 1 {
			return "On " + m.OriginAt + " this wallet received a transfer from an address on " + list + when + "." + that
		}
		return "Funds reached this wallet " + itoa(m.Hops) + " transfers away from an address on " + list + when + ", through " + itoa(m.Hops-1) + " other wallet" + plural(m.Hops-1) + "." + sanctionsOriginTiming(m.OriginAt, rel)
	case sanctionsSent:
		if m.Hops == 1 {
			return "On " + m.OriginAt + " this wallet sent a transfer to an address on " + list + when + "." + that
		}
		return "Funds from this wallet reached an address on " + list + when + " " + itoa(m.Hops) + " transfers later, through " + itoa(m.Hops-1) + " other wallet" + plural(m.Hops-1) + "." + sanctionsOriginTiming(m.OriginAt, rel)
	}
	return ""
}

func sanctionsOriginTiming(at, rel string) string {
	if at == "" || rel == "" {
		return ""
	}
	return " That activity of the listed address was on " + at + ", " + rel + "."
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// LoadSanctionsScreen reads the stored screen for a set of wallets.
func LoadSanctionsScreen(ctx context.Context, db *gorm.DB, wallets []string) (*SanctionsScreen, error) {
	type runRow struct {
		FinishedAt     time.Time
		ListDay        time.Time
		IndexedThrough *time.Time
		Capped         bool
		Lists          string
		Note           string
	}
	var run runRow
	err := db.WithContext(ctx).Raw(`SELECT finished_at, list_day, indexed_through, capped, lists::text AS lists, note FROM tax_sanctions_runs ORDER BY id DESC LIMIT 1`).Scan(&run).Error
	if err != nil {
		return nil, err
	}
	if run.FinishedAt.IsZero() {
		return sanctionsUnavailable("The sanctions screen has not run yet."), nil
	}
	out := &SanctionsScreen{
		Status: "screened", Notice: sanctionsNotice, MaxHops: sanctionsMaxHops,
		ScreenedAt: run.FinishedAt.UTC().Format(time.RFC3339), IndexedThrough: dayOf(run.IndexedThrough),
		Lists: []SanctionsListVersion{}, Matches: []SanctionsMatch{}, Methodology: sanctionsMethodologyURL,
	}
	// The list files the screen was computed from, not ones downloaded since.
	var used []sanctionsListDay
	_ = json.Unmarshal([]byte(run.Lists), &used)
	for _, src := range sanctions.Sources {
		found := false
		for _, d := range used {
			if d.Source != src.ID {
				continue
			}
			found = true
			out.Lists = append(out.Lists, SanctionsListVersion{
				Source: d.Source, Title: src.Title, Day: d.Day, Published: d.Published,
				SHA256: d.SHA256, Addresses: d.Addresses, CrossCheck: d.CrossCheck,
			})
			if d.Day < run.ListDay.Format("2006-01-02") {
				out.Incomplete = append(out.Incomplete, src.Title+" could not be downloaded on "+run.ListDay.Format("2006-01-02")+"; the copy from "+d.Day+" was used.")
			}
		}
		if !found {
			out.Incomplete = append(out.Incomplete, src.Title+" has not been downloaded yet.")
		}
	}
	if run.Note != "" {
		out.Incomplete = append(out.Incomplete, run.Note)
	}
	type matchRow struct {
		Wallet      string
		Relation    string
		Source      string
		MatchKey    string
		Hops        int
		OriginAt    *time.Time
		OriginTx    string
		OriginPlace string
		Path        string
		Address     string
		Coin        string
		Entity      string
		Program     string
		ListedOn    *time.Time
		Category    string
	}
	var rows []matchRow
	if len(wallets) > 0 {
		// The listed address's details are the ones the screen ran with.
		if err := db.WithContext(ctx).Raw(`
			SELECT e.wallet, e.relation, e.source, e.match_key, e.hops, e.origin_at, e.origin_tx, e.origin_place, e.path::text AS path,
			       e.address, e.coin, e.entity, e.program, e.listed_on, e.category
			FROM tax_sanctions_exposure e
			WHERE e.wallet IN ?
			ORDER BY e.hops, e.origin_at, e.wallet, e.source, e.match_key`, wallets).Scan(&rows).Error; err != nil {
			return nil, err
		}
	}
	for _, r := range rows {
		m := SanctionsMatch{
			Wallet: r.Wallet, Relation: r.Relation, Hops: r.Hops, ListedAddress: r.MatchKey, List: r.Source,
			ListTitle: listTitle(r.Source), OriginAt: dayOf(r.OriginAt), OriginTx: r.OriginTx, OriginPlace: r.OriginPlace,
			Coin: r.Coin, Entity: r.Entity, Program: r.Program, RecordedAs: r.Category,
		}
		if r.Address != "" {
			m.ListedAddress = r.Address
		}
		if r.ListedOn != nil {
			m.ListedOn = r.ListedOn.Format("2006-01-02")
			if m.ListingTiming = listingTiming(m.OriginAt, m.ListedOn); m.ListingTiming != "" {
				before := m.ListingTiming == "before"
				m.BeforeListing = &before
			}
		}
		m.Path = decodeSanctionsPath(r.Path)
		m.Statement = sanctionsStatement(m)
		out.Matches = append(out.Matches, m)
	}
	out.Summary = sanctionsSummary(out, len(wallets))
	return out, nil
}

func sanctionsSummary(s *SanctionsScreen, wallets int) string {
	gaps := ""
	if len(s.Incomplete) > 0 {
		gaps = " Not yet screened: " + strings.Join(s.Incomplete, " ")
	}
	if len(s.Matches) == 0 {
		subject := "this wallet's"
		if wallets > 1 {
			subject = "these wallets'"
		}
		if gaps != "" {
			return "No match in the part screened. No address on the OFAC, EU, UK or UN sanctions lists appears in the screened part of " + subject + " indexed Cosmos Hub history, directly or within " + itoa(sanctionsMaxHops) + " transfers." + gaps
		}
		return "No address on the OFAC, EU, UK or UN sanctions lists appears in " + subject + " indexed Cosmos Hub history, directly or within " + itoa(sanctionsMaxHops) + " transfers."
	}
	byHop := map[int]int{}
	named, events := 0, 0
	for _, m := range s.Matches {
		switch {
		case m.Relation == sanctionsNamed:
			named++
		case m.RecordedAs != "" && !sanctionsFundFlows[m.RecordedAs]:
			events++
		default:
			byHop[m.Hops]++
		}
	}
	hops := make([]int, 0, len(byHop))
	for h := range byHop {
		hops = append(hops, h)
	}
	sort.Ints(hops)
	var parts []string
	for _, h := range hops {
		n := byHop[h]
		switch h {
		case 0:
			parts = append(parts, itoa(n)+" listed address"+pluralEs(n)+" in the report")
		default:
			parts = append(parts, itoa(n)+" link"+plural(n)+" "+itoa(h)+" transfer"+plural(h)+" away")
		}
	}
	if events > 0 {
		parts = append(parts, itoa(events)+" other recorded event"+plural(events)+" with a listed address")
	}
	if named > 0 {
		parts = append(parts, itoa(named)+" memo"+plural(named)+" or routing instruction"+plural(named)+" naming a listed address")
	}
	return "The screen found " + strings.Join(parts, ", ") + ". Each is listed below with its date and transaction." + gaps
}

func pluralEs(n int) string {
	if n == 1 {
		return ""
	}
	return "es"
}

// handleSanctionsScreen serves the stored screen for one or more wallets.
func (s *Server) handleSanctionsScreen(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	addrParam := q.Get(apiAddresses)
	if addrParam == "" {
		addrParam = q.Get(apiAddress)
	}
	wallets := normalizedWalletScope(splitNonEmpty(addrParam, ","))
	if len(wallets) == 0 {
		writeTaxError(w, assetReviewInputError{errors.New("address required")})
		return
	}
	if len(wallets) > 50 {
		writeTaxError(w, assetReviewInputError{errors.New("at most 50 addresses")})
		return
	}
	chain := chainParam(q.Get(apiChain))
	w.Header().Set(apiContentType, apiJSONContentType)
	screen := s.sanctionsScreen(r.Context(), chain, wallets)
	writeJSON(w, map[string]any{apiChain: publicChain(chain), "sanctions_screen": screen, "methodology": SanctionsMethodology})
}

// sanctionsScreen never fails a report: a read error becomes an
// "unavailable" block that says so.
func (s *Server) sanctionsScreen(ctx context.Context, chain string, wallets []string) *SanctionsScreen {
	if chain != "mainnet" {
		return sanctionsUnavailable("The sanctions screen covers the Cosmos Hub mainnet only.")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lower := make([]string, len(wallets))
	for i, w := range wallets {
		lower[i] = strings.ToLower(w)
	}
	screen, err := LoadSanctionsScreen(ctx, s.db, lower)
	if err != nil {
		return sanctionsUnavailable("The sanctions screen could not be read just now.")
	}
	return screen
}
