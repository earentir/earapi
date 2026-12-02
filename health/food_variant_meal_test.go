package health

import "testing"

func TestScaleItemUsesPickedCutPrepNotDefault(t *testing.T) {
	root := t.TempDir()
	db, err := OpenSharedDB(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(db, root, "u")
	if err != nil {
		t.Fatal(err)
	}
	skinlessCooked, withSkinCooked := 103.0, 197.0
	f, err := st.AddFood(Food{
		Name: "chicken ribs",
		Kind: FoodKindRaw,
		Variants: &FoodVariants{
			Enabled:     true,
			DefaultCut:  "skinless",
			DefaultPrep: "cooked",
			Skinless:    FoodCutProfile{Cooked: &FoodNutritionPer100{KcalPer100g: &skinlessCooked}},
			WithSkin:    FoodCutProfile{Cooked: &FoodNutritionPer100{KcalPer100g: &withSkinCooked}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	it := MealItem{Name: "chicken ribs - With skin - cooked", FoodID: f.ID, Grams: 100, Cut: "with_skin", Prep: "cooked"}
	if err := st.ScaleItemFromFood(&it); err != nil {
		t.Fatal(err)
	}
	if it.Kcal < 196 || it.Kcal > 198 {
		t.Fatalf("kcal %v want ~197 (with skin cooked), not default skinless 103", it.Kcal)
	}
	if st.FoodCount() != 1 {
		t.Fatalf("foods %d", st.FoodCount())
	}
}

func TestScaleItemKeepsAliasPlusVariantSuffix(t *testing.T) {
	root := t.TempDir()
	db, err := OpenSharedDB(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(db, root, "u")
	if err != nil {
		t.Fatal(err)
	}
	skinlessCooked, withSkinCooked := 103.0, 197.0
	f, err := st.AddFood(Food{
		Name: "Chicken, meat and skin, cooked",
		Kind: FoodKindRaw,
		Variants: &FoodVariants{
			Enabled:     true,
			DefaultCut:  "skinless",
			DefaultPrep: "cooked",
			Skinless:    FoodCutProfile{Cooked: &FoodNutritionPer100{KcalPer100g: &skinlessCooked}},
			WithSkin:    FoodCutProfile{Cooked: &FoodNutritionPer100{KcalPer100g: &withSkinCooked}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddFoodAlias(f.ID, "chicken breast"); err != nil {
		t.Fatal(err)
	}
	it := MealItem{Name: "chicken breast - With skin - cooked", FoodID: f.ID, Grams: 200, Cut: "with_skin", Prep: "cooked"}
	if err := st.ScaleItemFromFood(&it); err != nil {
		t.Fatal(err)
	}
	if it.FoodID != f.ID {
		t.Fatalf("food_id %q dropped", it.FoodID)
	}
	if it.Kcal < 393 || it.Kcal > 395 {
		t.Fatalf("kcal %v want ~394 (197*200/100)", it.Kcal)
	}
}

func TestMealLineBaseNameStripsAsciiAndLegacyVariantSuffix(t *testing.T) {
	if got := mealLineBaseName("chicken breast - With skin - cooked"); got != "chicken breast" {
		t.Fatalf("ascii %q", got)
	}
	if got := mealLineBaseName("chicken breast — With skin · cooked"); got != "chicken breast" {
		t.Fatalf("legacy %q", got)
	}
}

func TestPrepareMealSlotDoesNotEnsureFoodFromPer100(t *testing.T) {
	root := t.TempDir()
	db, err := OpenSharedDB(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(db, root, "u")
	if err != nil {
		t.Fatal(err)
	}
	k := 197.0
	meal := MealSlot{
		Items: []MealItem{{Name: "chicken ribs", FoodID: "missing", Grams: 100, KcalPer100g: &k}},
	}
	created, err := st.PrepareMealSlot(&meal, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(created) != 0 {
		t.Fatalf("created %+v", created)
	}
	if st.FoodCount() != 0 {
		t.Fatalf("catalog %d", st.FoodCount())
	}
	if meal.Kcal < 196 || meal.Kcal > 198 {
		t.Fatalf("kcal %v", meal.Kcal)
	}
}
