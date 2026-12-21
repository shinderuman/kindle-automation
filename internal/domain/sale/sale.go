package sale

import "fmt"

type Thresholds struct {
	SaleThreshold     float64
	PointPercent      float64
	PriceChangeAmount float64
}

type Input struct {
	CurrentPrice float64
	MaxPrice     float64
	PastPrice    float64
	Points       int
	Coupon       bool
}

type Conditions struct {
	PriceDrop     bool
	PastPriceDrop bool
	Points        bool
	PointRate     bool
	Coupon        bool
}

func (c Conditions) Any() bool {
	return c.PriceDrop || c.PastPriceDrop || c.Points || c.PointRate || c.Coupon
}

func Evaluate(in Input, th Thresholds) Conditions {
	c := Conditions{}
	if in.MaxPrice-in.CurrentPrice >= th.SaleThreshold {
		c.PriceDrop = true
	}
	if in.CurrentPrice > 0 && in.PastPrice-in.CurrentPrice >= th.SaleThreshold {
		c.PastPriceDrop = true
	}
	if float64(in.Points) >= th.SaleThreshold {
		c.Points = true
	}
	if in.CurrentPrice > 0 && pointRatePercent(in) >= th.PointPercent {
		c.PointRate = true
	}
	if in.Coupon {
		c.Coupon = true
	}
	return c
}

func pointRatePercent(in Input) float64 {
	return float64(in.Points) / in.CurrentPrice * 100
}

func NotificationLines(in Input, c Conditions, couponText string) []string {
	var lines []string
	if c.PriceDrop {
		lines = append(lines, fmt.Sprintf("✅ 最高額との価格差 %d円", int(in.MaxPrice-in.CurrentPrice)))
	}
	if c.PastPriceDrop {
		lines = append(lines, fmt.Sprintf("✅ 過去価格差 %d円", int(in.PastPrice-in.CurrentPrice)))
	}
	if c.Points {
		lines = append(lines, fmt.Sprintf("✅ ポイント %dpt", in.Points))
	}
	if c.PointRate {
		lines = append(lines, fmt.Sprintf("✅ ポイント還元 %.1f%%", pointRatePercent(in)))
	}
	if c.Coupon {
		if couponText != "" {
			lines = append(lines, fmt.Sprintf("✅ クーポンあり (%s)", couponText))
		} else {
			lines = append(lines, "✅ クーポンあり")
		}
	}
	return lines
}

type PriceChangeKind int

const (
	NoChange PriceChangeKind = iota
	PriceUp
	PriceDown
)

func EvaluatePriceChange(oldCurrent, current float64, amount float64) (PriceChangeKind, int) {
	if oldCurrent == 0 {
		return NoChange, 0
	}
	diff := current - oldCurrent
	switch {
	case diff >= amount:
		return PriceUp, int(diff)
	case diff <= -amount:
		return PriceDown, int(diff)
	default:
		return NoChange, 0
	}
}
