package sanctions

import (
	"strings"
	"testing"
)

// Test vectors are spec examples (BIP-173, EIP-55, the Bitcoin genesis
// address) and synthetic bytes, never addresses from a list.
const (
	genesisBTC = "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"
	bip173     = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	eip55Mixed = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
)

func synthetic(b byte) []byte {
	p := make([]byte, 20)
	for i := range p {
		p[i] = b + byte(i)
	}
	return p
}

func TestClassify(t *testing.T) {
	cosmos := Bech32Encode("cosmos", synthetic(1))
	evmos := Bech32Encode("evmos", synthetic(1))
	cases := []struct {
		in   string
		kind string
		keys []string
	}{
		{genesisBTC, KindBase58, []string{genesisBTC}},
		{genesisBTC[:len(genesisBTC)-1] + "b", "", nil},
		{bip173, KindSegwit, []string{bip173}},
		{strings.ToUpper(bip173), KindSegwit, []string{bip173}},
		{eip55Mixed, KindEVM, []string{strings.ToLower(eip55Mixed)}},
		{cosmos, KindBech32, []string{cosmos, EVMKey(synthetic(1))}},
		{evmos, KindBech32, []string{evmos, EVMKey(synthetic(1))}},
		{cosmos[:len(cosmos)-1] + "q", "", nil},
		{"notanaddressatallbutlongenough", "", nil},
	}
	for _, c := range cases {
		kind, keys := Classify(c.in)
		if kind != c.kind || strings.Join(keys, ",") != strings.Join(c.keys, ",") {
			t.Errorf("Classify(%q) = %q %v, want %q %v", c.in, kind, keys, c.kind, c.keys)
		}
	}
}

func TestBech32RoundTrip(t *testing.T) {
	for _, n := range []int{20, 32} {
		p := make([]byte, n)
		for i := range p {
			p[i] = byte(i * 7)
		}
		s := Bech32Encode("osmo", p)
		hrp, got, ok := Bech32Payload(s)
		if !ok || hrp != "osmo" || string(got) != string(p) {
			t.Fatalf("round trip %d bytes: %q %x %t", n, hrp, got, ok)
		}
	}
	if _, _, ok := Bech32Payload("Cosmos1" + Bech32Encode("cosmos", synthetic(3))[7:]); ok {
		t.Fatal("mixed case accepted")
	}
}

func TestTokens(t *testing.T) {
	text := "send to " + genesisBTC + " or " + eip55Mixed + " memo " + genesisBTC + " junk 1111111111111111111111111111"
	toks := Tokens(text)
	if len(toks) != 2 || toks[0].Text != genesisBTC || toks[1].Kind != KindEVM {
		t.Fatalf("Tokens = %+v", toks)
	}
}

func TestMatchKey(t *testing.T) {
	if MatchKey(" "+eip55Mixed+" ") != strings.ToLower(eip55Mixed) {
		t.Fatal("0x not lowercased")
	}
	if MatchKey(genesisBTC) != genesisBTC {
		t.Fatal("base58 changed")
	}
	if MatchKey("44AFFq5kSiGBoZ") != "44AFFq5kSiGBoZ" {
		t.Fatal("raw form changed")
	}
}

const ofacFixture = `<?xml version="1.0" encoding="utf-8"?>
<Sanctions xmlns="https://sanctionslistservice.ofac.treas.gov/api/PublicationPreview/exports/ADVANCED_XML">
 <DateOfIssue><Year>2026</Year><Month>12</Month><Day>2</Day></DateOfIssue>
 <ReferenceValueSets><FeatureTypeValues>
  <FeatureType ID="344">Digital Currency Address - XBT</FeatureType>
  <FeatureType ID="345">Digital Currency Address - ETH</FeatureType>
  <FeatureType ID="8">Place of Birth</FeatureType>
 </FeatureTypeValues></ReferenceValueSets>
 <DistinctParties>
  <DistinctParty FixedRef="1"><Profile ID="1">
   <Identity><Alias Primary="false"><DocumentedName><DocumentedNamePart><NamePartValue>Other Name</NamePartValue></DocumentedNamePart></DocumentedName></Alias>
    <Alias Primary="true"><DocumentedName><DocumentedNamePart><NamePartValue>Example</NamePartValue></DocumentedNamePart><DocumentedNamePart><NamePartValue>Party</NamePartValue></DocumentedNamePart></DocumentedName></Alias></Identity>
   <Feature FeatureTypeID="344"><FeatureVersion><VersionDetail DetailTypeID="1432">` + genesisBTC + `</VersionDetail></FeatureVersion></Feature>
   <Feature FeatureTypeID="345"><FeatureVersion><VersionDetail DetailTypeID="1432">` + eip55Mixed + `</VersionDetail></FeatureVersion></Feature>
   <Feature FeatureTypeID="8"><FeatureVersion><VersionDetail>Somewhere</VersionDetail></FeatureVersion></Feature>
  </Profile></DistinctParty>
  <DistinctParty FixedRef="2"><Profile ID="2"><Identity><Alias Primary="true"><DocumentedName><DocumentedNamePart><NamePartValue>No Address</NamePartValue></DocumentedNamePart></DocumentedName></Alias></Identity></Profile></DistinctParty>
 </DistinctParties>
 <SanctionsEntries>
  <SanctionsEntry ID="1" ProfileID="1">
   <EntryEvent><Date><Year>2022</Year><Month>8</Month><Day>8</Day></Date></EntryEvent>
   <EntryEvent><Date><Year>2023</Year><Month>1</Month><Day>5</Day></Date></EntryEvent>
   <SanctionsMeasure SanctionsTypeID="1"><Comment>CYBER2</Comment></SanctionsMeasure>
   <SanctionsMeasure SanctionsTypeID="3"><Comment>ignored</Comment></SanctionsMeasure>
  </SanctionsEntry>
 </SanctionsEntries>
</Sanctions>`

func TestParseOFACAdvanced(t *testing.T) {
	l, err := ParseOFACAdvanced([]byte(ofacFixture))
	if err != nil {
		t.Fatal(err)
	}
	if l.Published != "2026-12-02" || l.Entries != 2 || len(l.Addresses) != 2 {
		t.Fatalf("list = %+v", l)
	}
	for _, a := range l.Addresses {
		if a.Entity != "Example Party" || a.Program != "CYBER2" || a.ListedOn != "2022-08-08" {
			t.Errorf("address = %+v", a)
		}
	}
	eth := l.Addresses[0]
	if eth.Coin != "ETH" || eth.Key != strings.ToLower(eip55Mixed) || eth.Address != eip55Mixed {
		t.Errorf("eth = %+v", eth)
	}
}

func TestParseEU(t *testing.T) {
	raw := `<export xmlns="http://eu.europa.ec/fpi/fsd/export" generationDate="2026-11-27T10:00:00.000+01:00">
 <sanctionEntity designationDate="2024-05-20">
  <remark>Digital currency address: ` + genesisBTC + `</remark>
  <regulation programme="RUS" publicationDate="2024-05-21"/>
  <nameAlias wholeName="Nom" nameLanguage="FR"/><nameAlias wholeName="Name EN" nameLanguage="EN"/>
 </sanctionEntity>
 <sanctionEntity><remark>Phone 1234567890123456789012345678</remark><nameAlias wholeName="Nobody"/></sanctionEntity>
 <sanctionEntity><remark>Bitcoin wallet ` + bip173 + `</remark>
  <regulation programme="CYB" publicationDate="2020-07-30"/><regulation programme="CYB" publicationDate="2021-01-01"/>
  <nameAlias wholeName="Second"/></sanctionEntity>
</export>`
	l, err := ParseEU([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if l.Published != "2026-11-27" || l.Entries != 3 || len(l.Addresses) != 2 {
		t.Fatalf("list = %+v", l)
	}
	byKey := map[string]Listed{}
	for _, a := range l.Addresses {
		byKey[a.Key] = a
	}
	if a := byKey[genesisBTC]; a.Entity != "Name EN" || a.ListedOn != "2024-05-20" || a.Program != "RUS" || a.Coin != "XBT" {
		t.Errorf("first = %+v", a)
	}
	if a := byKey[bip173]; a.ListedOn != "2020-07-30" || a.Program != "CYB" {
		t.Errorf("second = %+v", a)
	}
}

func TestParseUK(t *testing.T) {
	raw := `<Designations><DateGenerated>02/12/2026</DateGenerated>
 <Designation><Names><Name><Name1>Alias</Name1><NameType>Alias</NameType></Name><Name><Name6>Primary</Name6><Name1>Person</Name1><NameType>Primary Name</NameType></Name></Names>
  <RegimeName>Cyber</RegimeName><DateDesignated>15/03/2023</DateDesignated>
  <OtherInformation>Ethereum wallet ` + eip55Mixed + `</OtherInformation></Designation>
 <Designation><Names><Name><Name1>Plain</Name1><NameType>Primary Name</NameType></Name></Names><OtherInformation>Registered ` + genesisBTC + `</OtherInformation></Designation>
</Designations>`
	l, err := ParseUK([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if l.Published != "2026-12-02" || l.Entries != 2 || len(l.Addresses) != 1 {
		t.Fatalf("list = %+v", l)
	}
	if a := l.Addresses[0]; a.Entity != "Person Primary" || a.ListedOn != "2023-03-15" || a.Program != "Cyber" || a.Key != strings.ToLower(eip55Mixed) {
		t.Errorf("address = %+v", a)
	}
}

func TestParseUN(t *testing.T) {
	raw := `<CONSOLIDATED_LIST dateGenerated="2026-12-03T00:00:00.000Z"><INDIVIDUALS>
 <INDIVIDUAL><FIRST_NAME>A</FIRST_NAME><SECOND_NAME>B</SECOND_NAME><UN_LIST_TYPE>DPRK</UN_LIST_TYPE><LISTED_ON>2017-06-02</LISTED_ON><COMMENTS1>Virtual currency wallet ` + genesisBTC + `</COMMENTS1></INDIVIDUAL>
 <INDIVIDUAL><FIRST_NAME>C</FIRST_NAME></INDIVIDUAL></INDIVIDUALS><ENTITIES/></CONSOLIDATED_LIST>`
	l, err := ParseUN([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if l.Published != "2026-12-03" || l.Entries != 2 || len(l.Addresses) != 1 {
		t.Fatalf("list = %+v", l)
	}
	if a := l.Addresses[0]; a.Entity != "A B" || a.ListedOn != "2017-06-02" || a.Program != "DPRK" {
		t.Errorf("address = %+v", a)
	}
}

func TestParseCrossCheck(t *testing.T) {
	got := ParseCrossCheck([]byte(eip55Mixed + "\n\n" + genesisBTC + "\n"))
	if len(got) != 2 || got[0] != strings.ToLower(eip55Mixed) {
		t.Fatalf("got %v", got)
	}
}

func TestParseEUCDATA(t *testing.T) {
	raw := `<export generationDate="2026-11-27T10:00:00"><sanctionEntity><remark><![CDATA[Bitcoin wallet ` + genesisBTC + `]]></remark><nameAlias wholeName="C"/></sanctionEntity></export>`
	l, err := ParseEU([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Addresses) != 1 || l.Addresses[0].Key != genesisBTC {
		t.Fatalf("CDATA remark: %+v", l.Addresses)
	}
}

func TestTokensGluedLengthByte(t *testing.T) {
	// A protobuf string field of 34 bytes is preceded by '"'; one of 66 by 'B'.
	got := Tokens("\x0aB" + genesisBTC + "\x12")
	if len(got) != 1 || got[0].Text != genesisBTC {
		t.Fatalf("tokens = %+v", got)
	}
}
