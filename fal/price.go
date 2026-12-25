package fal

// megapixel is the megapixel fal bills by (its pricing text: "1 megapixel is
// 1024 × 1024").
const megapixel = 1024 * 1024

// perMegapixel is a model's price on fal in nano-USD: the first output
// megapixel, then each further megapixel of output and of input images, each
// image rounded up to whole megapixels.
type perMegapixel struct {
	first, further int64
}

// prices are fal's published per-image prices (model pages, read 2026-11-22).
// fal reports no price per request (queue result, response headers, usage API
// by request id: none), so the figure is this table's: a model missing here
// has no price, and a price change at fal goes unnoticed until the table
// follows it.
var prices = map[string]perMegapixel{
	ModelFlux2Pro: {first: 30_000_000, further: 15_000_000},
}

// gptImage2Prices is fal's per-image table for GPT Image 2 at gptImageQuality
// (medium; read 2026-11-22), by output size. fal bills it by OpenAI's tokens,
// so the price is not linear in pixels: a square costs more than a larger
// landscape. A size takes the row of its shape nearest in area; the table has
// one square and one portrait row, so a ~2 MP square or portrait gets that
// row's price, an estimate. An edit's input tokens are not in the table and
// are not counted.
var gptImage2Prices = []struct {
	w, h    int
	nanoUSD int64
}{
	{1024, 768, 37_000_000},
	{1024, 1024, 53_000_000},
	{1024, 1536, 42_000_000},
	{1920, 1080, 40_000_000},
	{2560, 1440, 56_000_000},
	{3840, 2160, 101_000_000},
}

// Cost is what fal bills in nano-USD for one image of width×height made by
// model from inputs (each a base image's width and height, 0×0 when unknown:
// billed as one megapixel). It reports false for a model without a known
// price. The output size is the one sent to fal; Image may hold the size fal
// reports instead.
func Cost(model string, width, height int, inputs ...[2]int) (nanoUSD int64, ok bool) {
	if model == ModelGPTImage2 {
		return nearestGPTImage2Price(width, height), true
	}
	price, ok := prices[model]
	if !ok {
		return 0, false
	}
	further := megapixels(width, height) - 1
	for _, in := range inputs {
		further += megapixels(in[0], in[1])
	}
	return price.first + int64(further)*price.further, true
}

// nearestGPTImage2Price is the price of the gptImage2Prices row of w×h's
// shape nearest to it in area. Every shape has a row.
func nearestGPTImage2Price(w, h int) int64 {
	best, bestDelta := int64(0), -1
	for _, row := range gptImage2Prices {
		if shapeOf(row.w, row.h) != shapeOf(w, h) {
			continue
		}
		delta := row.w*row.h - w*h
		if delta < 0 {
			delta = -delta
		}
		if bestDelta < 0 || delta < bestDelta {
			best, bestDelta = row.nanoUSD, delta
		}
	}
	return best
}

// shapeOf is -1 portrait, 0 square (within 10%), 1 landscape.
func shapeOf(w, h int) int {
	switch {
	case w*10 > h*11:
		return 1
	case h*10 > w*11:
		return -1
	default:
		return 0
	}
}

// megapixels is w×h in fal's billed megapixels, rounded up, at least one.
func megapixels(w, h int) int {
	return max(1, (max(w, 0)*max(h, 0)+megapixel-1)/megapixel)
}
