package operator

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/Tylores/egot/sep"
)

// IntervalRate overrides the rate for [start, start+duration) in Unix seconds.
// Service can be "der", "dr", or empty to apply to both.
type IntervalRate struct {
	Start         int64   `json:"start"`
	Duration      uint32  `json:"duration"`
	Service       string  `json:"service,omitempty"`
	RateUSDPerKWh float64 `json:"rate_usd_per_kwh"`
}

type pricing struct {
	base       float64
	services   map[string]float64
	overrides  map[string][]IntervalRate
	tariff     []IntervalRate
	boundaries []int64
}

func validRate(rate float64) bool { return rate > 0 && !math.IsInf(rate, 0) }

func (r IntervalRate) end() int64 { return r.Start + int64(r.Duration) }

func orderRates(rates []IntervalRate) error {
	sort.Slice(rates, func(i, j int) bool { return rates[i].Start < rates[j].Start })
	for i, r := range rates {
		if !validRate(r.RateUSDPerKWh) || r.Start < 0 || r.end() <= r.Start {
			return fmt.Errorf("invalid rate or interval")
		}
		if i > 0 && rates[i-1].end() > r.Start {
			return fmt.Errorf("overlapping price intervals")
		}
	}
	return nil
}

func intervalPrice(rates []IntervalRate, at int64) float64 {
	i := sort.Search(len(rates), func(i int) bool { return rates[i].end() > at })
	if i < len(rates) && rates[i].Start <= at {
		return rates[i].RateUSDPerKWh
	}
	return 0
}

func (p pricing) at(service string, at int64) float64 {
	if rate := intervalPrice(p.overrides[service], at); rate > 0 {
		return rate
	}
	if rate := intervalPrice(p.overrides[""], at); rate > 0 {
		return rate
	}
	if rate := p.services[service]; rate > 0 {
		return rate
	}
	if rate := intervalPrice(p.tariff, at); rate > 0 {
		return rate
	}
	return p.base
}

func (p *pricing) apply(req SettlementRequest) error {
	if req.RateUSDPerKWh != 0 {
		if !validRate(req.RateUSDPerKWh) {
			return fmt.Errorf("invalid rate_usd_per_kwh")
		}
		p.base = req.RateUSDPerKWh
		p.tariff = nil
		p.boundaries = nil
	}
	p.services = req.ServiceRates
	for service, rate := range p.services {
		if (service != "der" && service != "dr") || !validRate(rate) {
			return fmt.Errorf("invalid service rate")
		}
	}
	p.overrides = make(map[string][]IntervalRate)
	for _, r := range req.IntervalRates {
		if r.Service != "" && r.Service != "der" && r.Service != "dr" {
			return fmt.Errorf("invalid interval service")
		}
		p.overrides[r.Service] = append(p.overrides[r.Service], r)
		p.boundaries = append(p.boundaries, r.Start, r.end())
	}
	for _, group := range p.overrides {
		if err := orderRates(group); err != nil {
			return err
		}
	}
	return nil
}

// The active profile is /tp/1. The zero consumption block of each TTI
// supplies its price. The seeded /tti/1 has no time bounds and is the default.
func (s *Service) tariffPricing() (pricing, error) {
	p := pricing{base: DefaultTariffRateUSDPerKWh}
	entries, err := s.repo.GetByPrefixWithError("tp:1")
	if err != nil {
		return p, err
	}
	multiplier := -3
	periods := make(map[string]*sep.TimeTariffInterval)
	for _, entry := range entries {
		switch v := entry.Value.(type) {
		case *sep.TariffProfile:
			if entry.Key == "tp:1" && v.PricePowerOfTenMultiplier != nil {
				multiplier = int(*v.PricePowerOfTenMultiplier)
			}
		case *sep.TimeTariffInterval:
			periods[entry.Key] = v
		}
	}
	for _, entry := range entries {
		c, ok := entry.Value.(*sep.ConsumptionTariffInterval)
		if !ok || c.StartValue != 0 || !strings.HasPrefix(entry.Key, "tp:1:rc:") {
			continue
		}
		key, _, ok := strings.Cut(entry.Key, ":cti:")
		if !ok {
			continue
		}
		rate := float64(c.Price) * math.Pow10(multiplier)
		if t := periods[key]; t != nil {
			start, end, active := activePeriod(t.RandomizableEvent)
			if !active {
				continue
			}
			p.tariff = append(p.tariff, IntervalRate{Start: start, Duration: uint32(end - start), RateUSDPerKWh: rate})
			p.boundaries = append(p.boundaries, start, end)
		} else if key == "tp:1:rc:1:tti:1" {
			if !validRate(rate) {
				return p, fmt.Errorf("invalid tariff price for %s", entry.Key)
			}
			p.base = rate
		}
	}
	return p, orderRates(p.tariff)
}

func (s *Service) ResolveTariffRateUSDPerKWh() float64 {
	p, err := s.tariffPricing()
	if err != nil {
		return DefaultTariffRateUSDPerKWh
	}
	return p.at("", s.Clock().Unix())
}
