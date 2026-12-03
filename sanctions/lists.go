package sanctions

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Source names one official list.
const (
	SourceOFAC = "ofac_sdn"
	SourceEU   = "eu_fsf"
	SourceUK   = "uk_fcdo"
	SourceUN   = "un_sc"
)

// SourceInfo describes where a list comes from and what to call it on a report.
type SourceInfo struct {
	ID    string
	Title string
	URL   string
	parse func([]byte) (*List, error)
}

// Sources are the official lists screened, in report order. Only the
// publishers' own files are used.
var Sources = []SourceInfo{
	{SourceOFAC, "OFAC Specially Designated Nationals (SDN) List", "https://sanctionslistservice.ofac.treas.gov/api/PublicationPreview/exports/SDN_ADVANCED.XML", ParseOFACAdvanced},
	{SourceEU, "EU Consolidated Financial Sanctions List", "https://webgate.ec.europa.eu/fsd/fsf/public/files/xmlFullSanctionsList_1_1/content?token=dG9rZW4tMjAxNw", ParseEU},
	{SourceUK, "UK Sanctions List", "https://sanctionslist.fcdo.gov.uk/docs/UK-Sanctions-List.xml", ParseUK},
	{SourceUN, "UN Security Council Consolidated List", "https://scsanctions.un.org/resources/xml/en/consolidated.xml", ParseUN},
}

// SourceByID finds a source.
func SourceByID(id string) (SourceInfo, bool) {
	for _, s := range Sources {
		if s.ID == id {
			return s, true
		}
	}
	return SourceInfo{}, false
}

// Parse reads one downloaded file of this source.
func (s SourceInfo) Parse(raw []byte) (*List, error) { return s.parse(raw) }

// CrossCheckURL is the community extraction of OFAC's addresses (0xB10C),
// used only to confirm our own reading of the OFAC file, never as a source.
const CrossCheckURL = "https://raw.githubusercontent.com/0xB10C/ofac-sanctioned-digital-currency-addresses/lists/sanctioned_addresses_%s.txt"

// Listed is one crypto address a list publishes.
type Listed struct {
	Address  string // as published
	Key      string // MatchKey(Address)
	Coin     string // the list's coin code (XBT, ETH, TRX, ...) or the form's
	Entity   string // the listed person's or entity's primary name
	Program  string // sanctions programme or regime
	ListedOn string // YYYY-MM-DD the person or entity was listed, "" if the file has none
}

// List is one parsed file.
type List struct {
	Published string // the publisher's date for this file, YYYY-MM-DD
	Entries   int    // listed persons and entities in the file
	Addresses []Listed
}

func (l *List) finish() {
	seen := map[string]bool{}
	out := l.Addresses[:0]
	for _, a := range l.Addresses {
		if a.Key == "" || seen[a.Key] {
			continue
		}
		seen[a.Key] = true
		out = append(out, a)
	}
	l.Addresses = out
	sort.Slice(l.Addresses, func(i, j int) bool { return l.Addresses[i].Key < l.Addresses[j].Key })
}

// Fetch downloads one URL with a size bound.
func Fetch(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "bryanlabs-cosmos-tax-sanctions/1 (+https://bryanlabs.net/tax/methodology#sanctions)")
	res, err := client.Do(req)
	if err != nil {
		// The error text can carry a redirect's signed URL; keep only the kind.
		var ue interface{ Timeout() bool }
		if errors.As(err, &ue) && ue.Timeout() {
			return nil, errors.New("download timed out")
		}
		return nil, errors.New("download failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download returned HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, errors.New("download interrupted")
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("download larger than %d bytes", limit)
	}
	return body, nil
}

// ParseCrossCheck reads one 0xB10C text file (an address per line).
func ParseCrossCheck(raw []byte) []string {
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, MatchKey(line))
		}
	}
	return out
}

func xmlDecoder(raw []byte) *xml.Decoder {
	d := xml.NewDecoder(bytes.NewReader(raw))
	d.Strict = false
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	return d
}

func ymd(y, m, d int) string {
	if y == 0 {
		return ""
	}
	if m == 0 {
		m = 1
	}
	if d == 0 {
		d = 1
	}
	return fmt.Sprintf("%04d-%02d-%02d", y, m, d)
}

// ParseOFACAdvanced reads OFAC's SDN_ADVANCED.XML: the crypto address
// features of each listed profile, its primary name, its programmes and the
// date the entry was created (the listing date).
func ParseOFACAdvanced(raw []byte) (*List, error) {
	type ofacDate struct {
		Year  int `xml:"Year"`
		Month int `xml:"Month"`
		Day   int `xml:"Day"`
	}
	type party struct {
		Profiles []struct {
			ID       string `xml:"ID,attr"`
			Identity []struct {
				Alias []struct {
					Primary bool `xml:"Primary,attr"`
					Names   []struct {
						Parts []string `xml:"DocumentedNamePart>NamePartValue"`
					} `xml:"DocumentedName"`
				} `xml:"Alias"`
			} `xml:"Identity"`
			Features []struct {
				TypeID  string   `xml:"FeatureTypeID,attr"`
				Details []string `xml:"FeatureVersion>VersionDetail"`
			} `xml:"Feature"`
		} `xml:"Profile"`
	}
	type entry struct {
		ProfileID string `xml:"ProfileID,attr"`
		Events    []struct {
			Date ofacDate `xml:"Date"`
		} `xml:"EntryEvent"`
		Measures []struct {
			TypeID  string `xml:"SanctionsTypeID,attr"`
			Comment string `xml:"Comment"`
		} `xml:"SanctionsMeasure"`
	}
	type profileAddrs struct {
		name  string
		addrs []Listed
	}
	l := &List{}
	coins := map[string]string{}
	profiles := map[string]*profileAddrs{}
	d := xmlDecoder(raw)
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("ofac xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "DateOfIssue":
			var v ofacDate
			if err := d.DecodeElement(&v, &se); err != nil {
				return nil, err
			}
			l.Published = ymd(v.Year, v.Month, v.Day)
		case "FeatureType":
			var v struct {
				ID   string `xml:"ID,attr"`
				Name string `xml:",chardata"`
			}
			if err := d.DecodeElement(&v, &se); err != nil {
				return nil, err
			}
			if c, ok := strings.CutPrefix(strings.TrimSpace(v.Name), "Digital Currency Address - "); ok {
				coins[v.ID] = c
			}
		case "DistinctParty":
			var p party
			if err := d.DecodeElement(&p, &se); err != nil {
				return nil, err
			}
			l.Entries++
			for _, pr := range p.Profiles {
				var addrs []Listed
				for _, f := range pr.Features {
					coin, ok := coins[f.TypeID]
					if !ok {
						continue
					}
					for _, a := range f.Details {
						if a = strings.TrimSpace(a); a != "" {
							addrs = append(addrs, Listed{Address: a, Key: MatchKey(a), Coin: coin})
						}
					}
				}
				if len(addrs) == 0 {
					continue
				}
				name := ""
			names:
				for _, id := range pr.Identity {
					for _, al := range id.Alias {
						if al.Primary && len(al.Names) > 0 {
							name = strings.Join(al.Names[0].Parts, " ")
							break names
						}
					}
				}
				profiles[pr.ID] = &profileAddrs{name: name, addrs: addrs}
			}
		case "SanctionsEntry":
			var e entry
			if err := d.DecodeElement(&e, &se); err != nil {
				return nil, err
			}
			p, ok := profiles[e.ProfileID]
			if !ok {
				continue
			}
			listed := ""
			for _, ev := range e.Events {
				if s := ymd(ev.Date.Year, ev.Date.Month, ev.Date.Day); s != "" && (listed == "" || s < listed) {
					listed = s
				}
			}
			var programs []string
			for _, m := range e.Measures {
				if m.TypeID == "1" && strings.TrimSpace(m.Comment) != "" {
					programs = append(programs, strings.TrimSpace(m.Comment))
				}
			}
			for _, a := range p.addrs {
				a.Entity, a.Program, a.ListedOn = p.name, strings.Join(programs, ", "), listed
				l.Addresses = append(l.Addresses, a)
			}
			delete(profiles, e.ProfileID)
		}
	}
	// A profile with no sanctions entry is still on the list as published.
	for _, p := range profiles {
		for _, a := range p.addrs {
			a.Entity = p.name
			l.Addresses = append(l.Addresses, a)
		}
	}
	if l.Entries == 0 {
		return nil, errors.New("ofac xml: no listed parties")
	}
	l.finish()
	return l, nil
}

// cryptoContext gates free-text extraction: the EU, UK and UN lists name
// addresses only in remarks, so an entry's text must talk about crypto
// before a checksummed string in it counts as a listed address.
var cryptoContext = regexp.MustCompile(`(?i)wallet|crypto|digital currency|virtual currency|virtual asset|blockchain|bitcoin|ethereum|\btron\b|\busdt\b|\bxbt\b|\bbtc\b|\beth\b|\btrx\b`)

// freeTextAddresses extracts checksummed addresses from an entry's text.
func freeTextAddresses(text string) []Listed {
	if !cryptoContext.MatchString(text) {
		return nil
	}
	var out []Listed
	for _, t := range Tokens(text) {
		if t.Kind == KindBech32 {
			// A Cosmos-style address in a remark is kept, but only when
			// the remark names it as a wallet (checked above).
			out = append(out, Listed{Address: t.Text, Key: t.Keys[0], Coin: hrpCoin(t.Text)})
			continue
		}
		out = append(out, Listed{Address: t.Text, Key: t.Keys[0], Coin: formCoin(t)})
	}
	return out
}

func hrpCoin(addr string) string {
	if i := strings.LastIndexByte(addr, '1'); i > 0 {
		return strings.ToUpper(addr[:i])
	}
	return ""
}

func formCoin(t Token) string {
	switch t.Kind {
	case KindEVM:
		return "EVM"
	case KindSegwit:
		if strings.HasPrefix(strings.ToLower(t.Text), "ltc1") {
			return "LTC"
		}
		return "XBT"
	case KindBase58:
		body, _ := base58CheckPayload(t.Text)
		switch body[0] {
		case 0x00, 0x05:
			return "XBT"
		case 0x41:
			return "TRX"
		case 0x30, 0x32:
			return "LTC"
		case 0x1e, 0x16:
			return "DOGE"
		case 0x4c, 0x10:
			return "DASH"
		}
	}
	return ""
}

// innerText is an element's whole inner XML, read for remarks and attributes.
type innerText struct {
	Inner string `xml:",innerxml"`
}

var (
	tagRe   = regexp.MustCompile(`<[^>]*>`)
	cdataRe = regexp.MustCompile(`(?s)<!\[CDATA\[(.*?)\]\]>`)
)

// plain is the character data of an element's inner XML: CDATA sections are
// kept as text, tags become spaces and entities are decoded.
func plain(inner string) string {
	var b strings.Builder
	last := 0
	for _, m := range cdataRe.FindAllStringSubmatchIndex(inner, -1) {
		b.WriteString(html.UnescapeString(tagRe.ReplaceAllString(inner[last:m[0]], " ")))
		b.WriteString(" " + inner[m[2]:m[3]] + " ")
		last = m[1]
	}
	b.WriteString(html.UnescapeString(tagRe.ReplaceAllString(inner[last:], " ")))
	return b.String()
}

// ParseEU reads the EU consolidated list (FSF XML 1.1).
func ParseEU(raw []byte) (*List, error) {
	type entity struct {
		innerText
		DesignationDate string `xml:"designationDate,attr"`
		Names           []struct {
			WholeName string `xml:"wholeName,attr"`
			Lang      string `xml:"nameLanguage,attr"`
		} `xml:"nameAlias"`
		Regs []struct {
			Programme string `xml:"programme,attr"`
			Pub       string `xml:"publicationDate,attr"`
		} `xml:"regulation"`
	}
	l := &List{}
	d := xmlDecoder(raw)
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("eu xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "export":
			for _, a := range se.Attr {
				if a.Name.Local == "generationDate" && len(a.Value) >= 10 {
					l.Published = a.Value[:10]
				}
			}
		case "sanctionEntity":
			var e entity
			if err := d.DecodeElement(&e, &se); err != nil {
				return nil, err
			}
			l.Entries++
			addrs := freeTextAddresses(plain(e.Inner) + " " + attrText(e.Inner))
			if len(addrs) == 0 {
				continue
			}
			name := ""
			for _, n := range e.Names {
				if name == "" || n.Lang == "EN" {
					if n.WholeName != "" {
						name = n.WholeName
					}
					if n.Lang == "EN" && name != "" {
						break
					}
				}
			}
			// The entity's designation date, or when the file has none the
			// earliest regulation that names it.
			listed, earliest := e.DesignationDate, ""
			var programs []string
			for _, r := range e.Regs {
				if r.Pub != "" && (earliest == "" || r.Pub < earliest) {
					earliest = r.Pub
				}
				if r.Programme != "" && !contains(programs, r.Programme) {
					programs = append(programs, r.Programme)
				}
			}
			if listed == "" {
				listed = earliest
			}
			for _, a := range addrs {
				a.Entity, a.Program, a.ListedOn = name, strings.Join(programs, ", "), listed
				l.Addresses = append(l.Addresses, a)
			}
		}
	}
	if l.Entries == 0 {
		return nil, errors.New("eu xml: no listed entities")
	}
	l.finish()
	return l, nil
}

var attrValRe = regexp.MustCompile(`="([^"]*)"`)

// attrText joins attribute values, where the EU file keeps some remarks.
func attrText(inner string) string {
	var b strings.Builder
	for _, m := range attrValRe.FindAllStringSubmatch(inner, -1) {
		b.WriteString(m[1])
		b.WriteByte(' ')
	}
	return b.String()
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// dmy turns DD/MM/YYYY into YYYY-MM-DD.
func dmy(s string) string {
	s = strings.TrimSpace(s)
	if t, err := time.Parse("02/01/2006", s); err == nil {
		return t.Format("2006-01-02")
	}
	return ""
}

// ParseUK reads the FCDO UK Sanctions List XML.
func ParseUK(raw []byte) (*List, error) {
	type designation struct {
		innerText
		DateDesignated string `xml:"DateDesignated"`
		Regime         string `xml:"RegimeName"`
		Names          []struct {
			Type string `xml:"NameType"`
			N1   string `xml:"Name1"`
			N2   string `xml:"Name2"`
			N3   string `xml:"Name3"`
			N4   string `xml:"Name4"`
			N5   string `xml:"Name5"`
			N6   string `xml:"Name6"`
		} `xml:"Names>Name"`
	}
	l := &List{}
	d := xmlDecoder(raw)
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("uk xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "DateGenerated":
			var v string
			if err := d.DecodeElement(&v, &se); err != nil {
				return nil, err
			}
			l.Published = dmy(v)
		case "Designation":
			var e designation
			if err := d.DecodeElement(&e, &se); err != nil {
				return nil, err
			}
			l.Entries++
			addrs := freeTextAddresses(plain(e.Inner))
			if len(addrs) == 0 {
				continue
			}
			name := ""
			for _, n := range e.Names {
				if n.Type == "Primary Name" {
					var parts []string
					for _, p := range []string{n.N1, n.N2, n.N3, n.N4, n.N5, n.N6} {
						if p = strings.TrimSpace(p); p != "" {
							parts = append(parts, p)
						}
					}
					name = strings.Join(parts, " ")
					break
				}
			}
			for _, a := range addrs {
				a.Entity, a.Program, a.ListedOn = name, strings.TrimSpace(e.Regime), dmy(e.DateDesignated)
				l.Addresses = append(l.Addresses, a)
			}
		}
	}
	if l.Entries == 0 {
		return nil, errors.New("uk xml: no designations")
	}
	l.finish()
	return l, nil
}

// ParseUN reads the UN Security Council consolidated list XML.
func ParseUN(raw []byte) (*List, error) {
	type person struct {
		innerText
		First    string `xml:"FIRST_NAME"`
		Second   string `xml:"SECOND_NAME"`
		Third    string `xml:"THIRD_NAME"`
		ListType string `xml:"UN_LIST_TYPE"`
		ListedOn string `xml:"LISTED_ON"`
	}
	l := &List{}
	d := xmlDecoder(raw)
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("un xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "CONSOLIDATED_LIST":
			for _, a := range se.Attr {
				if a.Name.Local == "dateGenerated" && len(a.Value) >= 10 {
					l.Published = a.Value[:10]
				}
			}
		case "INDIVIDUAL", "ENTITY":
			var e person
			if err := d.DecodeElement(&e, &se); err != nil {
				return nil, err
			}
			l.Entries++
			addrs := freeTextAddresses(plain(e.Inner))
			if len(addrs) == 0 {
				continue
			}
			var parts []string
			for _, p := range []string{e.First, e.Second, e.Third} {
				if p = strings.TrimSpace(p); p != "" {
					parts = append(parts, p)
				}
			}
			listed := strings.TrimSpace(e.ListedOn)
			if len(listed) > 10 {
				listed = listed[:10]
			}
			for _, a := range addrs {
				a.Entity, a.Program, a.ListedOn = strings.Join(parts, " "), strings.TrimSpace(e.ListType), listed
				l.Addresses = append(l.Addresses, a)
			}
		}
	}
	if l.Entries == 0 {
		return nil, errors.New("un xml: no listed individuals or entities")
	}
	l.finish()
	return l, nil
}
