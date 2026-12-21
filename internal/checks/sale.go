package checks

import (
	"context"
	"fmt"
	"strings"

	"github.com/shinderuman/kindle-automation/internal/domain/book"
	"github.com/shinderuman/kindle-automation/internal/domain/sale"
)

func (r *Runner) checkSale(ctx context.Context, asin string) error {
	product, err := r.catalog.Product(ctx, asin)
	if err != nil {
		return err
	}
	if product.Format != "kindle" {
		return fmt.Errorf("expected Kindle, got %s", product.Format)
	}
	if product.PriceYen == nil || *product.PriceYen <= 0 {
		return fmt.Errorf("purchase price unavailable for Kindle edition")
	}
	now := r.now()
	price := book.NewPrice(float64(*product.PriceYen))
	thresholds := r.config.SaleThresholds()
	var message string
	applied, err := r.tracked.UpdateOneBook(ctx, asin, func(old book.KindleBook) book.KindleBook {
		updated := book.UpdatePriceHistory(old, price, now)
		updated.CreatedAt = old.CreatedAt
		input := sale.Input{CurrentPrice: price.Yen(), MaxPrice: updated.MaxPrice.Yen(), Coupon: product.HasCoupon}
		if product.PastPriceYen != nil {
			input.PastPrice = float64(*product.PastPriceYen)
		}
		if product.Points != nil {
			input.Points = *product.Points
		}
		conditions := sale.Evaluate(input, thresholds)
		message = ""
		if conditions.Any() {
			lines := sale.NotificationLines(input, conditions, product.Coupon)
			message = fmt.Sprintf("📚 セール情報: %s\n条件達成: %s\n%s", updated.Title, strings.Join(lines, " "), updated.URL)
		} else if kind, diff := sale.EvaluatePriceChange(old.CurrentPrice.Yen(), price.Yen(), thresholds.PriceChangeAmount); kind != sale.NoChange {
			prefix := "📈 プチ値上がり情報:"
			if kind == sale.PriceDown {
				prefix = "📉 プチ値下がり情報:"
			}
			message = fmt.Sprintf("%s %s\n価格変動: %.0f円 → %.0f円 (%d円)\n%s",
				prefix, updated.Title, old.CurrentPrice.Yen(), price.Yen(), diff, updated.URL)
		}
		return updated
	})
	if err == nil && applied && message != "" {
		_ = r.notify.Notify(ctx, message)
	}
	return err
}
