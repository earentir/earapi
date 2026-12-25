package health

import (
	"regexp"
	"strings"
)

var (
	noteKcalPer100gRe = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*kcal.+?per\s*100\s*g`)
	noteSodMgPer100gRe = regexp.MustCompile(`(?i)\(?~?(\d+(?:\.\d+)?)\s*mg\)?[^.]{0,24}per\s*100\s*g`)
	noteSaltGPer100gRe = regexp.MustCompile(`(?i)salt\s*(\d+(?:\.\d+)?)\s*g.+?per\s*100\s*g`)
)

// parseNutrientsFromNotes pulls per-100g numbers from markdown catalog notes (labels, bullets).
func parseNutrientsFromNotes(notes string) (kcal, sod *float64) {
	notes = strings.TrimSpace(notes)
	if notes == "" {
		return nil, nil
	}
	if m := noteKcalPer100gRe.FindStringSubmatch(notes); len(m) > 1 {
		v := parseFloatLoose(m[1])
		kcal = &v
	}
	if m := noteSodMgPer100gRe.FindStringSubmatch(notes); len(m) > 1 {
		v := parseFloatLoose(m[1])
		sod = &v
	} else if m := noteSaltGPer100gRe.FindStringSubmatch(notes); len(m) > 1 {
		v := SodiumMgFromSaltPer100g(parseFloatLoose(m[1]))
		sod = &v
	}
	return kcal, sod
}

func kcalPer100FromLabel(f *Food) *float64 {
	if f == nil || f.LabelGrams == nil || f.LabelKcal == nil {
		return nil
	}
	g, k := *f.LabelGrams, *f.LabelKcal
	if g <= 0 || k <= 0 {
		return nil
	}
	v := k / g * 100
	return &v
}

func sodPer100FromLabel(f *Food) *float64 {
	if f == nil || f.LabelGrams == nil || f.LabelSodiumMg == nil {
		return nil
	}
	g, s := *f.LabelGrams, *f.LabelSodiumMg
	if g <= 0 || s < 0 {
		return nil
	}
	v := s / g * 100
	return &v
}

func nutrientsForMealItem(it *MealItem, f *Food) (kcal, sod *float64) {
	if f != nil && it != nil && f.Variants != nil && f.Variants.Enabled {
		cut := strings.TrimSpace(it.Cut)
		prep := strings.TrimSpace(it.Prep)
		if cut != "" || prep != "" {
			if cut == "" {
				cut = f.Variants.DefaultCut
			}
			if prep == "" {
				prep = f.Variants.DefaultPrep
			}
			if n := variantNutrition(f.Variants, cut, prep); n != nil {
				if n.KcalPer100g != nil || n.SodiumMgPer100g != nil {
					return n.KcalPer100g, n.SodiumMgPer100g
				}
			}
		}
	}
	return nutrientsForFood(f)
}

// applyOneOffMealItem keeps posted plate kcal/sodium and drops catalog/stock links.
func applyOneOffMealItem(it *MealItem) bool {
	if it == nil || !it.OneOff {
		return false
	}
	it.FoodID = ""
	it.StockLotID = ""
	it.Cut = ""
	it.Prep = ""
	it.KcalPer100g = nil
	it.SodiumMgPer100g = nil
	it.Parts = nil
	if strings.TrimSpace(it.Name) == "" {
		it.Name = "One-off"
	}
	return true
}

func scaleMealItemFromPer100(it *MealItem) bool {
	if it == nil || it.Grams <= 0 {
		return false
	}
	if it.KcalPer100g != nil {
		it.Kcal = *it.KcalPer100g * it.Grams / 100
	}
	if it.SodiumMgPer100g != nil {
		it.SodiumMg = *it.SodiumMgPer100g * it.Grams / 100
	}
	return it.Kcal > 0 || it.SodiumMg > 0
}

func nutrientsForFood(f *Food) (kcal, sod *float64) {
	if f == nil {
		return nil, nil
	}
	if isFytroFood(f) {
		z := 0.0
		// ~120 mg Na per 1 g weighed on plate (see Food Data notes).
		sodPer100 := 12000.0
		return &z, &sodPer100
	}
	kcal, sod = f.KcalPer100g, f.SodiumMgPer100g
	if lk := kcalPer100FromLabel(f); lk != nil {
		kcal = lk
	}
	if ls := sodPer100FromLabel(f); ls != nil {
		sod = ls
	}
	nk, ns := parseNutrientsFromNotes(f.Notes)
	if kcal == nil {
		kcal = nk
	}
	if sod == nil {
		sod = ns
	}
	return kcal, sod
}

func cleanFoodDisplayName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimLeft(name, "*")
	name = strings.TrimRight(name, "*")
	return strings.TrimSpace(name)
}
