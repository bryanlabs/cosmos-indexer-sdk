package taxapi

import (
	"bytes"
	"encoding/csv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func holdingTestDate(t *testing.T, value string) time.Time {
	t.Helper()
	date, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return date
}

// Exercise the emitted form, Schedule D buckets and CSV parts, not only the
// helper: each acquisition path must use the same calendar-day rule.
func TestHoldingPeriodReportCalendarBoundaries(t *testing.T) {
	cases := []struct {
		name, acquired, sold string
		long                 bool
	}{
		{"nonleap_end_february", "2023-02-28T00:00:00Z", "2024-02-29T23:59:59Z", false},
		{"nonleap_first_long", "2023-02-28T23:59:59Z", "2024-03-01T00:00:00Z", true},
		{"nonleap_penultimate", "2023-02-27T23:59:59Z", "2024-02-28T00:00:00Z", true},
		{"leap_span_before", "2020-02-28T00:00:00Z", "2021-02-27T23:59:59Z", false},
		{"leap_span_exact_anniversary", "2020-02-28T00:00:00Z", "2021-02-28T00:00:00Z", false},
		{"leap_span_anniversary", "2020-02-28T00:00:00Z", "2021-02-28T23:59:59Z", false},
		{"leap_span_next_day", "2020-02-28T23:59:59Z", "2021-03-01T00:00:00Z", true},
		{"leap_day_exact_anniversary", "2020-02-29T00:00:00Z", "2021-02-28T00:00:00Z", false},
		{"leap_day_anniversary", "2020-02-29T00:00:00Z", "2021-02-28T23:59:59Z", false},
		{"leap_day_next_day", "2020-02-29T23:59:59Z", "2021-03-01T00:00:00Z", true},
		{"ordinary_exact_anniversary", "2021-06-01T00:00:00Z", "2022-06-01T00:00:00Z", false},
		{"ordinary_anniversary", "2021-06-01T00:00:00Z", "2022-06-01T23:59:59Z", false},
		{"ordinary_next_day", "2021-06-01T23:59:59Z", "2022-06-02T00:00:00Z", true},
		{"utc_anniversary", "2020-02-28T23:30:00-02:00", "2021-03-01T23:59:59Z", true},
		{"utc_same_day", "2020-02-28T23:30:00-02:00", "2021-03-01T00:30:00+02:00", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			acquired, sold := holdingTestDate(t, tc.acquired), holdingTestDate(t, tc.sold)
			for _, path := range []string{"reward", "fee", "manual_disposal", "manual_receipt", "nft_buy", "nft_mint", "genesis", "genesis_decided"} {
				t.Run(path, func(t *testing.T) {
					basis := d(2)
					in := Row{Time: acquired, Direction: "in", Category: apiReward, Symbol: apiSymbolATOM, Amount: d(1), PriceUSD: basis}
					out := Row{Time: sold, Direction: apiOut, Category: apiTransfer, Symbol: apiSymbolATOM, Amount: d(1), PriceUSD: d(5), ValueUSD: d(5)}
					switch path {
					case "fee":
						out.Category = apiFee
					case "manual_disposal":
						out.ManualBasisUSD, out.ManualAcquiredDate = &basis, &acquired
					case "manual_receipt":
						in.ManualBasisUSD, in.ManualAcquiredDate = &basis, &acquired
					case "nft_buy", "nft_mint":
						in.Category, out.Category = apiNFTSale, apiNFTSale
						if path == "nft_mint" {
							in.Category = apiNFTMint
						}
						in.Asset, out.Asset, in.ValueUSD = "synthetic/1", "synthetic/1", basis
					case "genesis", "genesis_decided":
						in.Category = genesisAllocation
						if path == "genesis_decided" {
							in.ManualBasisUSD, in.ManualAcquiredDate = &basis, &acquired
						}
					}
					form := Build8949([]Row{in, out})
					if in.Asset != "" {
						// The coin paid for the NFT has its own line.
						require.Len(t, form, 2)
						form = onlyNFTLines(form)
					}
					require.Len(t, form, 1)
					r := form[0]
					require.Equal(t, tc.long, r.LongTerm)
					require.True(t, r.Proceeds.Equal(d(5)))
					expectedBasis := basis
					if path == "genesis" {
						expectedBasis = d(0)
					}
					require.True(t, r.CostBasis.Equal(expectedBasis))
					require.True(t, r.GainLoss.Equal(d(5).Sub(expectedBasis)))
					if path == "genesis" {
						require.Equal(t, apiVariousDates, r.DateAcquired)
						require.True(t, r.BasisUnknown)
					} else {
						require.Equal(t, acquired.UTC().Format(apiUSDateLayout), r.DateAcquired)
						require.False(t, r.BasisUnknown)
					}
					schedule := BuildScheduleD(form)
					if tc.long {
						require.True(t, schedule.LongTermGainLoss.Equal(r.GainLoss))
						require.True(t, schedule.ShortTermGainLoss.IsZero())
					} else {
						require.True(t, schedule.ShortTermGainLoss.Equal(r.GainLoss))
						require.True(t, schedule.LongTermGainLoss.IsZero())
					}
					var buf bytes.Buffer
					require.NoError(t, Write8949CSV(&buf, form))
					records, err := csv.NewReader(strings.NewReader(buf.String())).ReadAll()
					require.NoError(t, err)
					require.Len(t, records, 2)
					part := "I (short-term)"
					if tc.long {
						part = "II (long-term)"
					}
					require.Equal(t, part, records[1][1])
				})
			}
		})
	}
}

func TestHoldingPeriodUnknownDateRemainsShortTerm(t *testing.T) {
	acquired := holdingTestDate(t, "2020-02-28T00:00:00Z")
	sold := acquired.AddDate(2, 0, 0)
	require.False(t, lotLongTerm(sold, lot{date: acquired, dateUnknown: true}))
	form := Build8949([]Row{{Time: sold, Direction: apiOut, Category: apiTransfer, Symbol: apiSymbolATOM, Amount: d(1), PriceUSD: d(5)}})
	require.Len(t, form, 1)
	require.False(t, form[0].LongTerm)
	require.True(t, form[0].BasisUnknown)
	require.Equal(t, apiVariousDates, form[0].DateAcquired)
}
