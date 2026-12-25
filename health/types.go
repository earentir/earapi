package health

// WeighIn is one scale reading (same calendar day may have several).
type WeighIn struct {
	ID        string  `json:"id"`
	Date      string  `json:"date"` // YYYY-MM-DD
	Kg        float64 `json:"kg"`
	RHRBpm    *int    `json:"rhr_bpm,omitempty"`
	Note      string  `json:"note,omitempty"`
	PostBM    bool    `json:"post_bm"`
	PreCoffee bool    `json:"pre_coffee"`
	PreFood   bool    `json:"pre_food"` // no food or liquids yet
	// Protocol is true when post_bm, pre_coffee, and pre_food are all set (legacy clients).
	Protocol bool   `json:"protocol,omitempty"`
	KgRaw    string `json:"kg_raw,omitempty"` // original text when kg was ambiguous
}

// Food is a catalog reference item with EU-style nutrition declaration per 100 g.
type Food struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	KcalPer100g     *float64 `json:"kcal_per_100g,omitempty"`
	SodiumMgPer100g *float64 `json:"sodium_mg_per_100g,omitempty"`
	EnergyKjPer100g *float64 `json:"energy_kj_per_100g,omitempty"`
	FatGPer100g     *float64 `json:"fat_g_per_100g,omitempty"`
	SaturatesGPer100g *float64 `json:"saturates_g_per_100g,omitempty"`
	CarbsGPer100g   *float64 `json:"carbs_g_per_100g,omitempty"`
	SugarsGPer100g  *float64 `json:"sugars_g_per_100g,omitempty"`
	ProteinGPer100g *float64 `json:"protein_g_per_100g,omitempty"`
	SaltGPer100g    *float64 `json:"salt_g_per_100g,omitempty"`
	LabelGrams      *float64 `json:"label_grams,omitempty"`       // pack/serving reference g (meal autocomplete)
	LabelKcal       *float64 `json:"label_kcal,omitempty"`        // kcal for LabelGrams (as printed)
	LabelSodiumMg   *float64 `json:"label_sodium_mg,omitempty"`   // sodium mg for LabelGrams (as printed / from salt)
	Notes           string   `json:"notes,omitempty"`
	// Kind is packed (shop label) or raw (cuts × raw/cooked). Empty on write is inferred.
	Kind            string        `json:"kind,omitempty"`
	// EdibleFraction applies when variants are off: weighed grams × fraction for scaling (0–1).
	EdibleFraction  *float64      `json:"edible_fraction,omitempty"`
	Variants        *FoodVariants `json:"variants,omitempty"` // optional cut (skinless / with skin) × prep (raw / cooked)
}

// MealItem is one line in a structured meal log: a catalog food + grams,
// or a dish (parts = recipe batch, grams = how much of the dish was eaten).
type MealItem struct {
	Name            string     `json:"name"`
	FoodID          string     `json:"food_id,omitempty"`
	StockLotID      string     `json:"stock_lot_id,omitempty"`
	// Cut / Prep select a raw-food variant (skinless|with_skin × raw|cooked). Empty = catalog default.
	Cut             string     `json:"cut,omitempty"`
	Prep            string     `json:"prep,omitempty"`
	Grams           float64    `json:"grams,omitempty"`
	Count           float64    `json:"count,omitempty"` // units eaten when markdown uses ×N (wafers, bars, …)
	Kcal            float64    `json:"kcal,omitempty"`
	SodiumMg        float64    `json:"sodium_mg,omitempty"`
	KcalPer100g     *float64   `json:"kcal_per_100g,omitempty"`      // one-off line density; does not write the catalog
	SodiumMgPer100g *float64   `json:"sodium_mg_per_100g,omitempty"`
	Note            string     `json:"note,omitempty"`
	// EdibleFraction overrides catalog yield for this line (0–1); omit to use food default.
	EdibleFraction  *float64   `json:"edible_fraction,omitempty"`
	// OneOff is a restaurant / manual plate: posted kcal is enough (name/grams/Na optional).
	// Not catalog- or stock-linked.
	OneOff          bool       `json:"one_off,omitempty"`
	Parts           []MealItem `json:"parts,omitempty"`
}

// MealSlot holds lunch, dinner, or snack for a day.
type MealSlot struct {
	Raw        string     `json:"raw,omitempty"`
	Items      []MealItem `json:"items,omitempty"`
	SodiumMg   float64    `json:"sodium_mg,omitempty"`
	Kcal       float64    `json:"kcal,omitempty"`
	KcalMargin float64    `json:"kcal_margin,omitempty"` // deprecated; always 0 (ignored)
}

// DayTotals are summed sodium/kcal for the day.
type DayTotals struct {
	SodiumMg float64 `json:"sodium_mg"`
	Kcal     float64 `json:"kcal"`
}

// Day is one calendar day's eating log.
type Day struct {
	Date         string              `json:"date"`
	Meals        map[string]MealSlot `json:"meals"`
	Totals       DayTotals           `json:"totals"`                  // summed meal slots after catalog + meal margin
	LegacyTotals DayTotals           `json:"legacy_totals,omitempty"` // markdown day column; UI hover only
	BP           string              `json:"bp,omitempty"`
	Walking      string              `json:"walking,omitempty"`
	Display      *DayDisplay         `json:"display,omitempty"` // bands + item gaps (server-only math)
}

// ValidMealSlots are accepted slot/type values.
var ValidMealSlots = map[string]bool{
	"lunch": true, "dinner": true, "snack": true,
}

// StockLot is a prepped batch (one meal-style set): Items are the full-batch ingredient lines (parts).
type StockLot struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	PreparedDate    string     `json:"prepared_date,omitempty"`
	BatchGrams      float64    `json:"batch_grams"`
	RemainingGrams  float64    `json:"remaining_grams"`
	Active          *bool      `json:"active,omitempty"`
	Items           []MealItem `json:"items,omitempty"`
	Notes           string     `json:"notes,omitempty"`
	KcalPer100g     *float64          `json:"kcal_per_100g,omitempty"`
	SodiumMgPer100g *float64          `json:"sodium_mg_per_100g,omitempty"`
	Usage           []StockMovement   `json:"usage,omitempty"`
}

// StockDraw logs grams from a lot onto a day slot.
type StockDraw struct {
	Date  string  `json:"date"`
	Slot  string  `json:"slot"`
	Grams float64 `json:"grams"`
}

// StockAdjust removes grams from a lot without logging a meal (household / discarded).
type StockAdjust struct {
	Grams float64 `json:"grams"` // 0 = all remaining
	Mode  string  `json:"mode"`  // household, discarded
}
