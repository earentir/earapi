package health

import "testing"

func TestOneOffMealKeepsPostedKcal(t *testing.T) {
	root := t.TempDir()
	db, err := OpenSharedDB(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(db, root, "u")
	if err != nil {
		t.Fatal(err)
	}
	k, s := 131.0, 1.0
	if _, err := st.AddFood(Food{ID: "pasta", Name: "Pasta", KcalPer100g: &k, SodiumMgPer100g: &s}); err != nil {
		t.Fatal(err)
	}
	meal := MealSlot{
		Items: []MealItem{{
			Name: "Pasta", Grams: 400, Kcal: 890, OneOff: true,
		}},
	}
	if _, err := st.PrepareMealSlot(&meal, nil); err != nil {
		t.Fatal(err)
	}
	it := meal.Items[0]
	if it.FoodID != "" {
		t.Fatalf("one-off must not link catalog, food_id=%q", it.FoodID)
	}
	if it.Kcal != 890 {
		t.Fatalf("kcal %v want 890", it.Kcal)
	}
	if meal.Kcal != 890 {
		t.Fatalf("slot kcal %v want 890", meal.Kcal)
	}
	if len(st.ListFoods()) != 1 {
		t.Fatalf("must not create foods, got %d", len(st.ListFoods()))
	}
}

func TestOneOffMealNoGapWhenKcalSet(t *testing.T) {
	root := t.TempDir()
	db, err := OpenSharedDB(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(db, root, "u")
	if err != nil {
		t.Fatal(err)
	}
	day := Day{
		Date: "2026-12-25",
		Meals: map[string]MealSlot{
			"dinner": {Items: []MealItem{
				{Name: "Taverna moussaka", Grams: 450, Kcal: 920, OneOff: true},
			}},
		},
	}
	dinner := day.Meals["dinner"]
	if _, err := st.PrepareMealSlot(&dinner, nil); err != nil {
		t.Fatal(err)
	}
	day.Meals["dinner"] = dinner
	if err := st.PutDay(day); err != nil {
		t.Fatal(err)
	}
	gaps := st.ListNutritionGaps("2026-12-25", "2026-12-25", 50)
	if len(gaps.Items) != 0 {
		t.Fatalf("gaps %+v", gaps.Items)
	}
}

func TestOneOffMealGapWithoutKcal(t *testing.T) {
	root := t.TempDir()
	db, err := OpenSharedDB(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(db, root, "u")
	if err != nil {
		t.Fatal(err)
	}
	day := Day{
		Date: "2026-12-25",
		Meals: map[string]MealSlot{
			"lunch": {Items: []MealItem{
				{Name: "Unknown restaurant plate", Grams: 400, OneOff: true},
			}},
		},
	}
	if err := st.PutDay(day); err != nil {
		t.Fatal(err)
	}
	gaps := st.ListNutritionGaps("2026-12-25", "2026-12-25", 50)
	if len(gaps.Items) != 1 || gaps.Items[0].Name != "Unknown restaurant plate" {
		t.Fatalf("gaps %+v", gaps.Items)
	}
}

func TestOneOffMealKcalOnly(t *testing.T) {
	root := t.TempDir()
	db, err := OpenSharedDB(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(db, root, "u")
	if err != nil {
		t.Fatal(err)
	}
	out, err := st.ApplyLog(DayLog{
		Date: "2026-12-25",
		Meals: []mealWriteBody{{
			Slot:    "snack",
			Replace: true,
			Items:   []MealItem{{Kcal: 350, OneOff: true}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	snack := out.Day.Meals["snack"]
	if snack.Kcal != 350 {
		t.Fatalf("snack kcal %v", snack.Kcal)
	}
	it := snack.Items[0]
	if !it.OneOff || it.Kcal != 350 || it.Grams != 0 || it.FoodID != "" {
		t.Fatalf("%+v", it)
	}
	if it.Name != "One-off" {
		t.Fatalf("name %q", it.Name)
	}
	gaps := st.ListNutritionGaps("2026-12-25", "2026-12-25", 50)
	if len(gaps.Items) != 0 {
		t.Fatalf("gaps %+v", gaps.Items)
	}
}

func TestLogOneOffMeal(t *testing.T) {
	root := t.TempDir()
	db, err := OpenSharedDB(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(db, root, "u")
	if err != nil {
		t.Fatal(err)
	}
	out, err := st.ApplyLog(DayLog{
		Date: "2026-12-25",
		Meals: []mealWriteBody{{
			Slot:    "dinner",
			Replace: true,
			Items: []MealItem{{
				Name: "Souvlaki shop", Grams: 380, Kcal: 1100, SodiumMg: 1800, OneOff: true,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dinner := out.Day.Meals["dinner"]
	if dinner.Kcal != 1100 {
		t.Fatalf("dinner kcal %v", dinner.Kcal)
	}
	if dinner.Items[0].FoodID != "" || !dinner.Items[0].OneOff {
		t.Fatalf("%+v", dinner.Items[0])
	}
}
