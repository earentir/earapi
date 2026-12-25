package health

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotFound     = errors.New("not found")
	ErrConflict     = errors.New("conflict")
	ErrInvalidInput = errors.New("invalid input")
)

// Store is one user's slice of the shared SQLite database.
type Store struct {
	mu      sync.Mutex
	db      *sql.DB
	userID  string
	userDir string
}

// NewStore attaches a user to the shared DB (healthdata/health.db).
func NewStore(db *sql.DB, dataRoot, username string) (*Store, error) {
	_ = os.MkdirAll(dataRoot, 0755)
	return &Store{db: db, userID: username, userDir: dataRoot}, nil
}

func (s *Store) UserDir() string { return s.userDir }

func (s *Store) isEmptyDB() (bool, error) {
	var n int
	err := s.db.QueryRow(`
		SELECT
		  (SELECT COUNT(*) FROM weigh_ins WHERE user_id = ?) +
		  (SELECT COUNT(*) FROM foods WHERE user_id = ?) +
		  (SELECT COUNT(*) FROM days WHERE user_id = ?)`,
		s.userID, s.userID, s.userID).Scan(&n)
	if err != nil {
		return true, err
	}
	return n == 0, nil
}

func (s *Store) IsEmpty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ok, err := s.isEmptyDB()
	return err != nil || ok
}

// ReplaceImported replaces all rows for this user. mdDir loads food aliases before scaling days.
func (s *Store) ReplaceImported(mdDir string, weights []WeighIn, foods []Food, days []Day, stock []StockLot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existingStock, _ := s.listStockLotsUnlocked()
	movSnap, _ := s.listAllStockMovementsUnlocked()
	stock = mergeImportedStockWithDB(existingStock, stock)
	for i := range stock {
		refreshStockLotNutrientsFromCatalog(&stock[i], foods)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	uid := s.userID
	for _, q := range []string{
		`DELETE FROM meal_slots WHERE user_id = ?`,
		`DELETE FROM days WHERE user_id = ?`,
		`DELETE FROM weigh_ins WHERE user_id = ?`,
		`DELETE FROM foods WHERE user_id = ?`,
		`DELETE FROM stock_lots WHERE user_id = ?`,
		`DELETE FROM food_aliases WHERE user_id = ?`,
	} {
		if _, err := tx.Exec(q, uid); err != nil {
			return err
		}
	}

	for _, w := range weights {
		if err := insertWeighInUser(tx, uid, w); err != nil {
			return err
		}
	}
	seenFood := map[string]bool{}
	for _, f := range foods {
		key := strings.ToLower(strings.TrimSpace(f.Name))
		if key == "" || seenFood[key] {
			continue
		}
		seenFood[key] = true
		if err := insertFoodUser(tx, uid, f); err != nil {
			return err
		}
	}
	for _, lot := range stock {
		if err := insertStockLotUser(tx, uid, lot); err != nil {
			return err
		}
		if prev, ok := movSnap[lot.ID]; ok && len(prev) > 0 {
			for _, m := range prev {
				if err := insertStockMovementUser(tx, uid, m); err != nil {
					return err
				}
			}
		} else if used := lot.BatchGrams - lot.RemainingGrams; used > 0.01 {
			m := StockMovement{
				LotID:     lot.ID,
				CreatedAt: time.Now().UTC().Format(time.RFC3339),
				Grams:     used,
				Kind:      "import",
				Note:      "Used before ledger (Misc / import)",
			}
			m.ID = UniqueSlug(lot.ID+"-import", map[string]bool{})
			if err := insertStockMovementUser(tx, uid, m); err != nil {
				return err
			}
		}
	}
	aliasSpecs, _ := LoadFoodAliasesFromMDDir(mdDir)
	aliasFoods := BuildAliasFoodMap(aliasSpecs, foods)
	if err := s.applyFoodAliasesTx(tx, uid, foods, aliasSpecs); err != nil {
		return err
	}
	for i := range days {
		dd := days[i]
		if dd.LegacyTotals.Kcal == 0 && dd.LegacyTotals.SodiumMg == 0 &&
			(dd.Totals.Kcal > 0 || dd.Totals.SodiumMg > 0) {
			dd.LegacyTotals = dd.Totals
		}
		ensureMealSlotFallbackItems(&dd)
		ScaleDayMealsFromCatalog(&dd, foods, stock, aliasFoods)
		repairZeroKcalSlotsFromRaw(&dd)
		RecomputeDayTotalsWithMargin(&dd, DefaultMealMarginPercent)
		if err := saveDayTxUser(tx, uid, &dd, DefaultMealMarginPercent); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, lot := range stock {
		_ = s.recomputeStockRemainingFromLedgerUnlocked(lot.ID)
	}
	return nil
}

func nullFloat(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func legacyCopiedFromTotals(d *Day) bool {
	if d == nil {
		return true
	}
	lk, ln := d.LegacyTotals.Kcal, d.LegacyTotals.SodiumMg
	if lk <= 0 && ln <= 0 {
		return true
	}
	return math.Round(lk) == math.Round(d.Totals.Kcal) && math.Round(ln) == math.Round(d.Totals.SodiumMg)
}

func (s *Store) preserveLegacyTotalsLocked(d *Day) {
	if d == nil || d.Date == "" {
		return
	}
	if d.LegacyTotals.Kcal > 0 || d.LegacyTotals.SodiumMg > 0 {
		if !legacyCopiedFromTotals(d) {
			return
		}
		d.LegacyTotals = DayTotals{}
	}
	ex, ok := s.readDayUnlocked(d.Date)
	if !ok {
		return
	}
	if !legacyCopiedFromTotals(ex) && (ex.LegacyTotals.Kcal > 0 || ex.LegacyTotals.SodiumMg > 0) {
		d.LegacyTotals = ex.LegacyTotals
	}
}

func saveDayTxUser(tx *sql.Tx, userID string, d *Day, marginPercent float64) error {
	if d.Meals == nil {
		d.Meals = map[string]MealSlot{}
	}
	RecomputeDayTotalsWithMargin(d, marginPercent)
	_, err := tx.Exec(`INSERT INTO days (user_id, date, bp, walking, total_sodium_mg, total_kcal, legacy_total_sodium_mg, legacy_total_kcal)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, date) DO UPDATE SET
		  bp=excluded.bp, walking=excluded.walking,
		  total_sodium_mg=excluded.total_sodium_mg, total_kcal=excluded.total_kcal,
		  legacy_total_sodium_mg=excluded.legacy_total_sodium_mg, legacy_total_kcal=excluded.legacy_total_kcal`,
		userID, d.Date, d.BP, d.Walking, d.Totals.SodiumMg, d.Totals.Kcal,
		d.LegacyTotals.SodiumMg, d.LegacyTotals.Kcal)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM meal_slots WHERE user_id = ? AND date = ?`, userID, d.Date); err != nil {
		return err
	}
	for slot, m := range d.Meals {
		items := encodeMealItemsJSON(m.Items)
		_, err := tx.Exec(`INSERT INTO meal_slots (user_id, date, slot, raw_text, sodium_mg, kcal, kcal_margin, items_json)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			userID, d.Date, slot, m.Raw, m.SodiumMg, m.Kcal, m.KcalMargin, string(items))
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) saveDayTx(tx *sql.Tx, d *Day, marginPercent float64) error {
	return saveDayTxUser(tx, s.userID, d, marginPercent)
}

// --- weight ---

func (s *Store) ListWeights(from, to string) []WeighIn {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := `SELECT id, date, kg, rhr_bpm, note, protocol, kg_raw, post_bm, pre_coffee, pre_food FROM weigh_ins WHERE user_id = ?`
	args := []any{s.userID}
	if from != "" {
		q += ` AND date >= ?`
		args = append(args, from)
	}
	if to != "" {
		q += ` AND date <= ?`
		args = append(args, to)
	}
	q += ` ORDER BY date ASC, id ASC`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanWeights(rows)
}

func scanWeights(rows *sql.Rows) []WeighIn {
	var out []WeighIn
	for rows.Next() {
		w, ok := scanWeighIn(rows)
		if ok {
			out = append(out, w)
		}
	}
	return out
}

func scanWeighIn(row interface{ Scan(dest ...any) error }) (WeighIn, bool) {
	var w WeighIn
	var rhr sql.NullInt64
	var prot, postBM, preCoffee, preFood int
	if err := row.Scan(&w.ID, &w.Date, &w.Kg, &rhr, &w.Note, &prot, &w.KgRaw, &postBM, &preCoffee, &preFood); err != nil {
		return WeighIn{}, false
	}
	if rhr.Valid {
		v := int(rhr.Int64)
		w.RHRBpm = &v
	}
	w.Protocol = prot != 0
	w.PostBM = postBM != 0
	w.PreCoffee = preCoffee != 0
	w.PreFood = preFood != 0
	applyWeighInConditions(&w)
	return w, true
}

// applyWeighInConditions maps legacy protocol-only writes onto the three flags, then derives protocol.
func applyWeighInConditions(w *WeighIn) {
	if w == nil {
		return
	}
	if w.Protocol && !w.PostBM && !w.PreCoffee && !w.PreFood {
		w.PostBM = true
		w.PreCoffee = true
		w.PreFood = true
	}
	w.Protocol = w.PostBM && w.PreCoffee && w.PreFood
}

func (s *Store) LatestWeight() (*WeighIn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(`SELECT id, date, kg, rhr_bpm, note, protocol, kg_raw, post_bm, pre_coffee, pre_food FROM weigh_ins
		WHERE user_id = ? ORDER BY date DESC, id DESC LIMIT 1`, s.userID)
	w, ok := scanWeighIn(row)
	if !ok {
		return nil, false
	}
	return &w, true
}

func (s *Store) AddWeight(w WeighIn) (WeighIn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w.Date == "" {
		w.Date = todayAthens()
	}
	if w.Kg <= 0 {
		return WeighIn{}, fmt.Errorf("%w: kg required", ErrInvalidInput)
	}
	applyWeighInConditions(&w)
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM weigh_ins WHERE user_id = ? AND date = ?`, s.userID, w.Date).Scan(&n)
	w.ID = fmt.Sprintf("w_%s_%d", w.Date, n+1)
	if err := insertWeighInUser(s.db, s.userID, w); err != nil {
		return WeighIn{}, err
	}
	return w, nil
}

func (s *Store) WeightByID(id string) (*WeighIn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.weightByIDUnlocked(id)
}

func (s *Store) weightByIDUnlocked(id string) (*WeighIn, bool) {
	row := s.db.QueryRow(`SELECT id, date, kg, rhr_bpm, note, protocol, kg_raw, post_bm, pre_coffee, pre_food FROM weigh_ins
		WHERE user_id = ? AND id = ?`, s.userID, id)
	w, ok := scanWeighIn(row)
	if !ok {
		return nil, false
	}
	return &w, true
}

func (s *Store) UpdateWeight(id string, patch WeighIn) (*WeighIn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.weightByIDUnlocked(id)
	if !ok {
		return nil, ErrNotFound
	}
	if patch.Date != "" {
		cur.Date = patch.Date
	}
	if patch.Kg > 0 {
		cur.Kg = patch.Kg
	}
	cur.Note = patch.Note
	cur.KgRaw = patch.KgRaw
	cur.PostBM = patch.PostBM
	cur.PreCoffee = patch.PreCoffee
	cur.PreFood = patch.PreFood
	cur.Protocol = patch.Protocol
	applyWeighInConditions(cur)
	if patch.RHRBpm != nil {
		cur.RHRBpm = patch.RHRBpm
	}
	if err := s.writeWeightUnlocked(*cur); err != nil {
		return nil, err
	}
	return cur, nil
}

func (s *Store) writeWeightUnlocked(w WeighIn) error {
	applyWeighInConditions(&w)
	_, err := s.db.Exec(`UPDATE weigh_ins SET date=?, kg=?, rhr_bpm=?, note=?, protocol=?, kg_raw=?, post_bm=?, pre_coffee=?, pre_food=? WHERE user_id = ? AND id=?`,
		w.Date, w.Kg, nullInt(w.RHRBpm), w.Note, boolInt(w.Protocol), w.KgRaw, boolInt(w.PostBM), boolInt(w.PreCoffee), boolInt(w.PreFood), s.userID, w.ID)
	return err
}

func (s *Store) DeleteWeight(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM weigh_ins WHERE user_id = ? AND id = ?`, s.userID, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func nullInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// --- foods ---

func (s *Store) ListFoods() []Food {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listFoodsUnlocked()
}

func (s *Store) listFoodsUnlocked() []Food {
	rows, err := s.db.Query(`SELECT id, name, kcal_per_100g, sodium_mg_per_100g, notes,
		energy_kj_per_100g, fat_g_per_100g, saturates_g_per_100g, carbs_g_per_100g, sugars_g_per_100g, protein_g_per_100g, salt_g_per_100g,
		label_grams, label_kcal, label_sodium_mg, variants_json, edible_fraction, kind
		FROM foods WHERE user_id = ? ORDER BY name`, s.userID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanFoods(rows)
}

func scanFoods(rows *sql.Rows) []Food {
	var out []Food
	for rows.Next() {
		f, ok := scanFoodRow(rows)
		if ok {
			out = append(out, f)
		}
	}
	return out
}

func scanFoodRow(rows *sql.Rows) (Food, bool) {
	var f Food
	var kcal, sod, kj, fat, sat, carb, sugar, protein, salt, labelG, labelKcal, labelSod, edibleFrac sql.NullFloat64
	var variantsJSON, kind string
	if err := rows.Scan(&f.ID, &f.Name, &kcal, &sod, &f.Notes,
		&kj, &fat, &sat, &carb, &sugar, &protein, &salt, &labelG, &labelKcal, &labelSod, &variantsJSON, &edibleFrac, &kind); err != nil {
		return Food{}, false
	}
	assignScannedFood(&f, kcal, sod, kj, fat, sat, carb, sugar, protein, salt, labelG, labelKcal, labelSod, edibleFrac, variantsJSON, kind)
	return f, true
}

func assignScannedFood(f *Food, kcal, sod, kj, fat, sat, carb, sugar, protein, salt, labelG, labelKcal, labelSod, edibleFrac sql.NullFloat64, variantsJSON, kind string) {
	assignNullFloat(&f.KcalPer100g, kcal)
	assignNullFloat(&f.SodiumMgPer100g, sod)
	assignNullFloat(&f.EnergyKjPer100g, kj)
	assignNullFloat(&f.FatGPer100g, fat)
	assignNullFloat(&f.SaturatesGPer100g, sat)
	assignNullFloat(&f.CarbsGPer100g, carb)
	assignNullFloat(&f.SugarsGPer100g, sugar)
	assignNullFloat(&f.ProteinGPer100g, protein)
	assignNullFloat(&f.SaltGPer100g, salt)
	assignNullFloat(&f.LabelGrams, labelG)
	assignNullFloat(&f.LabelKcal, labelKcal)
	assignNullFloat(&f.LabelSodiumMg, labelSod)
	assignNullFloat(&f.EdibleFraction, edibleFrac)
	f.Variants = decodeFoodVariantsJSON(variantsJSON)
	if k := NormalizeFoodKind(kind); k != "" {
		f.Kind = k
	} else {
		f.Kind = inferFoodKind(f)
	}
}

func assignNullFloat(dst **float64, n sql.NullFloat64) {
	if n.Valid {
		v := n.Float64
		*dst = &v
	}
}

func (s *Store) FoodByID(id string) (*Food, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.foodByIDUnlocked(id)
}

// EnsureFood upserts a catalog food. When name is new, BestFoodMatch is tried before insert.
// The bool is true only when a new DB row was created.
func (s *Store) EnsureFood(f Food) (Food, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := strings.TrimSpace(f.Name)
	if f.ID != "" {
		if cur, ok := s.foodByIDUnlocked(f.ID); ok {
			applyFoodPatch(cur, f)
			if err := s.writeFoodUnlocked(*cur); err != nil {
				return Food{}, false, err
			}
			return *cur, false, nil
		}
		if name == "" {
			return Food{}, false, fmt.Errorf("%w: unknown food id %q and no name", ErrInvalidInput, f.ID)
		}
	}
	if name == "" {
		return Food{}, false, fmt.Errorf("%w: name required", ErrInvalidInput)
	}
	var existingID string
	err := s.db.QueryRow(`SELECT id FROM foods WHERE user_id = ? AND name = ? COLLATE NOCASE`, s.userID, name).Scan(&existingID)
	if err == nil {
		cur, ok := s.foodByIDUnlocked(existingID)
		if !ok {
			return Food{}, false, err
		}
		applyFoodPatch(cur, f)
		if err := s.writeFoodUnlocked(*cur); err != nil {
			return Food{}, false, err
		}
		return *cur, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Food{}, false, err
	}
	if match, ok := BestFoodMatch(s.listFoodsUnlocked(), name); ok {
		cur, ok := s.foodByIDUnlocked(match.ID)
		if ok {
			patch := f
			patch.Name = ""
			patch.ID = ""
			applyFoodPatch(cur, patch)
			if err := s.writeFoodUnlocked(*cur); err != nil {
				return Food{}, false, err
			}
			return *cur, false, nil
		}
	}
	if f.KcalPer100g == nil && f.SodiumMgPer100g == nil {
		return Food{}, false, fmt.Errorf("%w: new food %q needs kcal_per_100g and/or sodium_mg_per_100g", ErrInvalidInput, name)
	}
	taken := map[string]bool{}
	rows, _ := s.db.Query(`SELECT id FROM foods WHERE user_id = ?`, s.userID)
	if rows != nil {
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			taken[id] = true
		}
		rows.Close()
	}
	f.Name = name
	if f.ID == "" {
		f.ID = UniqueSlug(name, taken)
	} else if taken[f.ID] {
		return Food{}, false, ErrConflict
	}
	prepareFoodForWrite(&f)
	if err := insertFoodUser(s.db, s.userID, f); err != nil {
		return Food{}, false, err
	}
	return f, true, nil
}

func applyFoodPatch(cur *Food, patch Food) {
	if patch.Name != "" {
		cur.Name = strings.TrimSpace(patch.Name)
	}
	if patch.KcalPer100g != nil {
		cur.KcalPer100g = patch.KcalPer100g
	}
	if patch.SodiumMgPer100g != nil {
		cur.SodiumMgPer100g = patch.SodiumMgPer100g
	}
	if patch.EnergyKjPer100g != nil {
		cur.EnergyKjPer100g = patch.EnergyKjPer100g
	}
	if patch.FatGPer100g != nil {
		cur.FatGPer100g = patch.FatGPer100g
	}
	if patch.SaturatesGPer100g != nil {
		cur.SaturatesGPer100g = patch.SaturatesGPer100g
	}
	if patch.CarbsGPer100g != nil {
		cur.CarbsGPer100g = patch.CarbsGPer100g
	}
	if patch.SugarsGPer100g != nil {
		cur.SugarsGPer100g = patch.SugarsGPer100g
	}
	if patch.ProteinGPer100g != nil {
		cur.ProteinGPer100g = patch.ProteinGPer100g
	}
	if patch.SaltGPer100g != nil {
		cur.SaltGPer100g = patch.SaltGPer100g
	}
	if patch.LabelGrams != nil {
		cur.LabelGrams = patch.LabelGrams
	}
	if patch.LabelKcal != nil {
		cur.LabelKcal = patch.LabelKcal
	}
	if patch.LabelSodiumMg != nil {
		cur.LabelSodiumMg = patch.LabelSodiumMg
	}
	if patch.Notes != "" {
		cur.Notes = patch.Notes
	}
	if k := NormalizeFoodKind(patch.Kind); k != "" {
		cur.Kind = k
	}
	if patch.Variants != nil {
		cur.Variants = patch.Variants
		if foodKind(cur) != FoodKindPacked {
			SyncFoodFromVariantDefault(cur)
		}
	}
	if patch.EdibleFraction != nil {
		cur.EdibleFraction = patch.EdibleFraction
	}
	if foodKind(cur) == FoodKindPacked {
		applyPackedNutritionToDefaultVariant(cur)
	}
	NormalizeFoodLabel(cur)
}

func (s *Store) writeFoodUnlocked(f Food) error {
	return execFoodUpdate(s.db, s.userID, f)
}

func (s *Store) AddFood(f Food) (Food, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := strings.TrimSpace(f.Name)
	if name == "" {
		return Food{}, fmt.Errorf("%w: name required", ErrInvalidInput)
	}
	var existingID string
	err := s.db.QueryRow(`SELECT id FROM foods WHERE user_id = ? AND name = ? COLLATE NOCASE`, s.userID, name).Scan(&existingID)
	if err == nil {
		return Food{}, ErrConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Food{}, err
	}
	taken := map[string]bool{}
	rows, _ := s.db.Query(`SELECT id FROM foods WHERE user_id = ?`, s.userID)
	if rows != nil {
		for rows.Next() {
			var id string
			_ = rows.Scan(&id)
			taken[id] = true
		}
		rows.Close()
	}
	f.Name = name
	if f.ID == "" {
		f.ID = UniqueSlug(name, taken)
	} else if taken[f.ID] {
		return Food{}, ErrConflict
	}
	prepareFoodForWrite(&f)
	if err := insertFoodUser(s.db, s.userID, f); err != nil {
		return Food{}, err
	}
	return f, nil
}

func (s *Store) UpdateFood(id string, patch Food) (*Food, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.foodByIDUnlocked(id)
	if !ok {
		return nil, ErrNotFound
	}
	applyFoodPatch(cur, patch)
	if err := execFoodUpdate(s.db, s.userID, *cur); err != nil {
		return nil, err
	}
	return cur, nil
}

func (s *Store) DeleteFood(id, replaceWith string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.transferFoodAliasRedirectsBeforeDelete(id, replaceWith); err != nil {
		return err
	}
	res, err := s.db.Exec(`DELETE FROM foods WHERE user_id = ? AND id = ?`, s.userID, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) FoodCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM foods WHERE user_id = ?`, s.userID).Scan(&n)
	return n
}

func (s *Store) foodByIDUnlocked(id string) (*Food, bool) {
	row := s.db.QueryRow(`SELECT id, name, kcal_per_100g, sodium_mg_per_100g, notes,
		energy_kj_per_100g, fat_g_per_100g, saturates_g_per_100g, carbs_g_per_100g, sugars_g_per_100g, protein_g_per_100g, salt_g_per_100g,
		label_grams, label_kcal, label_sodium_mg, variants_json, edible_fraction, kind
		FROM foods WHERE user_id = ? AND id = ?`, s.userID, id)
	var f Food
	var kcal, sod, kj, fat, sat, carb, sugar, protein, salt, labelG, labelKcal, labelSod, edibleFrac sql.NullFloat64
	var variantsJSON, kind string
	if err := row.Scan(&f.ID, &f.Name, &kcal, &sod, &f.Notes,
		&kj, &fat, &sat, &carb, &sugar, &protein, &salt, &labelG, &labelKcal, &labelSod, &variantsJSON, &edibleFrac, &kind); err != nil {
		return nil, false
	}
	assignScannedFood(&f, kcal, sod, kj, fat, sat, carb, sugar, protein, salt, labelG, labelKcal, labelSod, edibleFrac, variantsJSON, kind)
	return &f, true
}

// --- days ---

func (s *Store) readDayUnlocked(date string) (*Day, bool) {
	row := s.db.QueryRow(`SELECT date, bp, walking, total_sodium_mg, total_kcal, legacy_total_sodium_mg, legacy_total_kcal FROM days WHERE user_id = ? AND date = ?`, s.userID, date)
	var d Day
	if err := row.Scan(&d.Date, &d.BP, &d.Walking, &d.Totals.SodiumMg, &d.Totals.Kcal, &d.LegacyTotals.SodiumMg, &d.LegacyTotals.Kcal); err != nil {
		return nil, false
	}
	d.Meals = map[string]MealSlot{}
	rows, err := s.db.Query(`SELECT slot, raw_text, sodium_mg, kcal, kcal_margin, items_json FROM meal_slots WHERE user_id = ? AND date = ?`, s.userID, date)
	if err != nil {
		return &d, true
	}
	defer rows.Close()
	for rows.Next() {
		var slot, raw, itemsJSON string
		var m MealSlot
		if err := rows.Scan(&slot, &raw, &m.SodiumMg, &m.Kcal, &m.KcalMargin, &itemsJSON); err != nil {
			continue
		}
		m.Raw = raw
		m.Items = decodeMealItemsJSON(itemsJSON)
		d.Meals[slot] = m
	}
	if err := rows.Err(); err != nil {
		return nil, false
	}
	return &d, true
}

// scaleMealSlotsLenient fills item kcal/sodium from the food catalog when possible (read-only; errors ignored).
func (s *Store) scaleMealSlotsLenient(d *Day) {
	if d == nil || d.Meals == nil {
		return
	}
	foods := s.listFoodsUnlocked()
	active := make(map[string]bool)
	var scale func(*MealItem)
	scale = func(it *MealItem) {
		if len(it.Parts) > 0 {
			for i := range it.Parts {
				scale(&it.Parts[i])
			}
			_ = s.scaleDishUnlocked(it, active, foods)
			return
		}
		_ = s.scaleItemFromFoodUnlocked(it, active, foods)
	}
	for slot, m := range d.Meals {
		for i := range m.Items {
			scale(&m.Items[i])
		}
		d.Meals[slot] = m
	}
}

func (s *Store) saveDayLocked(d *Day) error {
	s.preserveLegacyTotalsLocked(d)
	margin := s.mealMarginPercentUnlocked()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.saveDayTx(tx, d, margin); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetDay(date string) (*Day, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.readDayUnlocked(date)
	if !ok {
		return nil, false
	}
	dd := *d
	if RepairDayMealImportArtifacts(&dd) {
		foods := s.listFoodsUnlocked()
		stock, _ := s.listStockLotsUnlocked()
		rebuildDayMealsFromRaw(&dd, foods, stock)
		_ = s.saveDayLocked(&dd)
		return &dd, true
	}
	foods := s.listFoodsUnlocked()
	s.enrichDayTotalsUnlocked(&dd)
	s.attachDayDisplayWithFoods(&dd, foods)
	return &dd, true
}

func (s *Store) ListDayDates() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT date FROM days WHERE user_id = ? ORDER BY date ASC`, s.userID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var dates []string
	for rows.Next() {
		var d string
		if rows.Scan(&d) == nil {
			dates = append(dates, d)
		}
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	return dates
}

func (s *Store) PatchDayMeta(date string, bp, walking *string) (*Day, error) {
	if date == "" {
		return nil, fmt.Errorf("%w: date required", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.readDayUnlocked(date)
	if !ok {
		d = &Day{Date: date, Meals: map[string]MealSlot{}}
	}
	if bp != nil {
		d.BP = *bp
	}
	if walking != nil {
		d.Walking = *walking
	}
	s.preserveLegacyTotalsLocked(d)
	margin := s.mealMarginPercentUnlocked()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.saveDayTx(tx, d, margin); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Store) PutDay(d Day) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.Date == "" {
		return fmt.Errorf("%w: date required", ErrInvalidInput)
	}
	if d.Meals == nil {
		d.Meals = map[string]MealSlot{}
	}
	s.preserveLegacyTotalsLocked(&d)
	margin := s.mealMarginPercentUnlocked()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.saveDayTx(tx, &d, margin); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteDay(date string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM days WHERE user_id = ? AND date = ?`, s.userID, date)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// applyMealWritesForDay applies multiple slot writes from one POST /log in a single transaction.
func (s *Store) applyMealWritesForDay(date string, bodies []mealWriteBody) (*Day, []Food, error) {
	var created []Food
	type pendingWrite struct {
		slot    string
		meal    MealSlot
		replace bool
	}
	writes := make([]pendingWrite, 0, len(bodies))
	for _, body := range bodies {
		slot, meal, err := mealFromWriteBody(body)
		if err != nil {
			return nil, nil, err
		}
		added, err := s.PrepareMealSlot(&meal, body.EnsureFoods)
		if err != nil {
			return nil, nil, err
		}
		created = append(created, added...)
		slot = strings.ToLower(strings.TrimSpace(slot))
		if !ValidMealSlots[slot] {
			return nil, nil, fmt.Errorf("%w: invalid slot", ErrInvalidInput)
		}
		writes = append(writes, pendingWrite{slot: slot, meal: meal, replace: body.Replace})
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.readDayUnlocked(date)
	if !ok {
		d = &Day{Date: date, Meals: map[string]MealSlot{}}
	}
	dayBefore := *d
	dayBefore.Meals = map[string]MealSlot{}
	for slot, m := range d.Meals {
		dayBefore.Meals[slot] = MealSlot{
			Raw:        m.Raw,
			Items:      append([]MealItem(nil), m.Items...),
			SodiumMg:   m.SodiumMg,
			Kcal:       m.Kcal,
			KcalMargin: m.KcalMargin,
		}
	}
	oldStockG := stockGramsByLotIDForDay(&dayBefore)
	for _, wr := range writes {
		slot := wr.slot
		meal := wr.meal
		replace := wr.replace
		var oldItems []MealItem
		if cur, exists := d.Meals[slot]; exists {
			oldItems = append([]MealItem(nil), cur.Items...)
		}
		cur, exists := d.Meals[slot]
		if replace || !exists {
			if replace && strings.TrimSpace(meal.Raw) == "" {
				meal.Raw = ""
			}
			d.Meals[slot] = meal
		} else {
			if meal.Raw != "" {
				if cur.Raw != "" {
					cur.Raw += " + " + meal.Raw
				} else {
					cur.Raw = meal.Raw
				}
			}
			cur.Items = append(cur.Items, meal.Items...)
			if meal.SodiumMg > 0 {
				cur.SodiumMg += meal.SodiumMg
			}
			if meal.Kcal > 0 {
				cur.Kcal += meal.Kcal
			}
			d.Meals[slot] = cur
		}
		_ = oldItems
	}
	if err := s.syncStockForDayChange(date, oldStockG, stockGramsByLotIDForDay(d)); err != nil {
		return nil, nil, err
	}
	margin := s.mealMarginPercentUnlocked()
	if DayHasCatalogLinkedItems(d) {
		RecomputeDayTotalsWithMargin(d, margin)
	}
	s.preserveLegacyTotalsLocked(d)
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if err := s.saveDayTx(tx, d, margin); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return d, created, nil
}

func (s *Store) UpsertMealSlot(date, slot string, meal MealSlot, replace bool) (*Day, error) {
	slot = strings.ToLower(strings.TrimSpace(slot))
	if !ValidMealSlots[slot] {
		return nil, fmt.Errorf("%w: invalid slot", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.readDayUnlocked(date)
	if !ok {
		d = &Day{Date: date, Meals: map[string]MealSlot{}}
	}
	var oldItems []MealItem
	if cur, exists := d.Meals[slot]; exists {
		oldItems = append([]MealItem(nil), cur.Items...)
	}
	cur, exists := d.Meals[slot]
	if replace || !exists {
		// Structured UI replace (items_json, no raw): never keep old markdown or GET will re-parse it over items.
		if replace && strings.TrimSpace(meal.Raw) == "" {
			meal.Raw = ""
		}
		d.Meals[slot] = meal
	} else {
		if meal.Raw != "" {
			if cur.Raw != "" {
				cur.Raw += " + " + meal.Raw
			} else {
				cur.Raw = meal.Raw
			}
		}
		cur.Items = append(cur.Items, meal.Items...)
		if meal.SodiumMg > 0 {
			cur.SodiumMg += meal.SodiumMg
		}
		if meal.Kcal > 0 {
			cur.Kcal += meal.Kcal
		}
		d.Meals[slot] = cur
	}
	mealAfter := d.Meals[slot]
	if err := s.syncStockForMealSlotChange(date, slot, oldItems, mealAfter.Items); err != nil {
		return nil, err
	}
	margin := s.mealMarginPercentUnlocked()
	if DayHasCatalogLinkedItems(d) {
		RecomputeDayTotalsWithMargin(d, margin)
	}
	s.preserveLegacyTotalsLocked(d)
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.saveDayTx(tx, d, margin); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Store) SetMealSlot(date, slot string, meal MealSlot) (*Day, error) {
	return s.UpsertMealSlot(date, slot, meal, true)
}

func (s *Store) DeleteMealSlot(date, slot string) (*Day, error) {
	slot = strings.ToLower(strings.TrimSpace(slot))
	if !ValidMealSlots[slot] {
		return nil, fmt.Errorf("%w: invalid slot", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.readDayUnlocked(date)
	if !ok {
		return nil, ErrNotFound
	}
	var oldItems []MealItem
	if m, ok := d.Meals[slot]; ok {
		oldItems = m.Items
	}
	delete(d.Meals, slot)
	if err := s.syncStockForMealSlotChange(date, slot, oldItems, nil); err != nil {
		return nil, err
	}
	s.preserveLegacyTotalsLocked(d)
	margin := s.mealMarginPercentUnlocked()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.saveDayTx(tx, d, margin); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Store) listStockLotsUnlocked() ([]StockLot, error) {
	rows, err := s.db.Query(`SELECT id, name, prepared_date, batch_grams, remaining_grams, active, items_json, notes, kcal_per_100g, sodium_mg_per_100g
		FROM stock_lots WHERE user_id = ? ORDER BY prepared_date DESC, name`, s.userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStockLots(rows)
}

// RecomputeDayTotals sums meal slots with default meal margin (+10%).
func RecomputeDayTotals(d *Day) {
	RecomputeDayTotalsWithMargin(d, DefaultMealMarginPercent)
}

// RecomputeDayTotalsWithMargin sums catalog per slot (unpadded), then +margin once on the day total.
func RecomputeDayTotalsWithMargin(d *Day, marginPercent float64) {
	if d == nil {
		return
	}
	var sod, kc float64
	for _, slot := range []string{"lunch", "dinner", "snack"} {
		m, ok := d.Meals[slot]
		if !ok {
			continue
		}
		if len(m.Items) > 0 {
			RecomputeMealSlotTotalsFromItems(&m)
		} else {
			FinalizeMealTotals(&m)
		}
		d.Meals[slot] = m
		sod += m.SodiumMg
		kc += m.Kcal
	}
	totK, totS := ApplyDayMarginTotals(kc, sod, marginPercent)
	d.Totals = DayTotals{SodiumMg: totS, Kcal: totK}
}

func (s *Store) mealMarginPercentUnlocked() float64 {
	return s.GetKcalBudgetSettings().MealMarginPercent
}

// enrichDayTotalsUnlocked rescales items, applies meal margin, and refreshes slot + day totals.
func (s *Store) enrichDayTotalsUnlocked(d *Day) {
	if d == nil {
		return
	}
	s.scaleMealSlotsLenient(d)
	margin := s.mealMarginPercentUnlocked()
	RecomputeDayTotalsWithMargin(d, margin)
}

func todayAthens() string {
	loc, err := time.LoadLocation("Europe/Athens")
	if err != nil {
		loc = time.UTC
	}
	return time.Now().In(loc).Format("2006-01-02")
}

// FilterDays returns days for list/search UI using stored totals (no per-row full nutrition recompute).
func (s *Store) FilterDays(from, to, exactDate, q, slot string, limit int) []Day {
	return s.filterDays(from, to, exactDate, q, slot, limit, false)
}

// FilterDaysComputed rescales meals and refreshes totals (export / when accuracy matters).
func (s *Store) FilterDaysComputed(from, to, exactDate, q, slot string, limit int) []Day {
	return s.filterDays(from, to, exactDate, q, slot, limit, true)
}

func (s *Store) filterDays(from, to, exactDate, q, slot string, limit int, enrich bool) []Day {
	s.mu.Lock()
	defer s.mu.Unlock()
	sqlQ := `SELECT date FROM days WHERE user_id = ?`
	args := []any{s.userID}
	if exactDate != "" {
		sqlQ += ` AND date = ?`
		args = append(args, exactDate)
	}
	if from != "" {
		sqlQ += ` AND date >= ?`
		args = append(args, from)
	}
	if to != "" {
		sqlQ += ` AND date <= ?`
		args = append(args, to)
	}
	sqlQ += ` ORDER BY date DESC`
	rows, err := s.db.Query(sqlQ, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var dates []string
	for rows.Next() {
		var dt string
		if rows.Scan(&dt) != nil {
			continue
		}
		dates = append(dates, dt)
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	var out []Day
	var foods []Food
	for _, dt := range dates {
		d, ok := s.readDayUnlocked(dt)
		if !ok {
			continue
		}
		if slot != "" {
			slot = strings.ToLower(slot)
			m, has := d.Meals[slot]
			if !has || mealEmpty(m) {
				continue
			}
			if q != "" && !mealMatchesQuery(m, q) {
				continue
			}
		} else if q != "" && !dayMatchesQuery(d, q) {
			continue
		}
		if enrich {
			s.enrichDayTotalsUnlocked(d)
			if foods == nil {
				foods = s.listFoodsUnlocked()
			}
			s.attachDayDisplayWithFoods(d, foods)
		} else {
			s.attachDayDisplayLight(d)
		}
		out = append(out, *d)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	if limit <= 0 && from == "" && to == "" && exactDate == "" && q == "" && slot == "" {
		if len(out) > 14 {
			out = out[:14]
		}
	}
	return out
}

func mealEmpty(m MealSlot) bool {
	return strings.TrimSpace(m.Raw) == "" && len(m.Items) == 0
}

func mealMatchesQuery(m MealSlot, q string) bool {
	q = strings.ToLower(q)
	if strings.Contains(strings.ToLower(m.Raw), q) {
		return true
	}
	for _, it := range m.Items {
		if strings.Contains(strings.ToLower(it.Name), q) || strings.Contains(strings.ToLower(it.Note), q) {
			return true
		}
	}
	return false
}

func dayMatchesQuery(d *Day, q string) bool {
	q = strings.ToLower(q)
	for _, slot := range []string{"lunch", "dinner", "snack"} {
		if mealMatchesQuery(d.Meals[slot], q) {
			return true
		}
	}
	if strings.Contains(strings.ToLower(d.BP), q) || strings.Contains(strings.ToLower(d.Walking), q) {
		return true
	}
	return false
}

func (s *Store) ScaleItemFromFood(it *MealItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scaleItemFromFoodUnlocked(it, nil, nil)
}

func (s *Store) scaleItemFromFoodUnlocked(it *MealItem, active map[string]bool, foods []Food) error {
	if applyOneOffMealItem(it) {
		return nil
	}
	if len(it.Parts) > 0 {
		return s.scaleDishUnlocked(it, active, foods)
	}
	if foods == nil {
		foods = s.listFoodsUnlocked()
	}
	if it.Grams <= 0 {
		FillMealItemGramsFromCount(it, foods)
	}
	if it.Grams <= 0 {
		return nil
	}
	scaleFromCatalog := func() bool {
		var f *Food
		var ok bool
		persistID := false
		if it.FoodID != "" {
			f, ok = s.foodByIDOrAliasUnlocked(it.FoodID)
			if ok && f != nil && strings.TrimSpace(it.Name) != "" {
				als := s.listAliasStringsForFoodUnlocked(f.ID)
				if !mealLineKeepsFoodWithAliases(it.Name, f, als) {
					if aliasF, aliasOK := s.foodByAliasUnlocked(mealLineBaseName(it.Name)); !aliasOK || aliasF == nil || aliasF.ID != f.ID {
						it.FoodID = ""
						it.Cut = ""
						it.Prep = ""
						f, ok = nil, false
					}
				}
			}
		}
		if !ok {
			if byExact, okExact := s.foodByAliasUnlocked(it.Name); okExact {
				f, ok = byExact, true
				persistID = true
			} else if byFuzzy, okFuzzy := s.bestFoodByAliasUnlocked(it.Name); okFuzzy {
				f, ok = byFuzzy, true
				persistID = true
			} else if byStrict, okStrict := UniqueStrictFoodMatch(foods, it.Name); okStrict {
				f, ok = byStrict, true
				persistID = true
			} else {
				f, ok = BestFoodMatch(foods, it.Name)
			}
		}
		if !ok || f == nil {
			return false
		}
		if persistID && it.FoodID == "" {
			it.FoodID = f.ID
		}
		if strings.TrimSpace(it.Name) == "" {
			it.Name = f.Name
		}
		kcal100, sod100 := nutrientsForMealItem(it, f)
		if kcal100 != nil && (it.Kcal == 0 || stalePer100KcalLine(it, *kcal100)) {
			it.Kcal = mealItemKcalFromFood(it, f, kcal100)
		}
		if sod100 != nil && it.SodiumMg == 0 {
			it.SodiumMg = *sod100 * nutritionGramsForItem(it, f) / 100
		}
		return it.Kcal > 0
	}
	if scaleFromCatalog() {
		return nil
	}
	if scaleMealItemFromPer100(it) {
		return nil
	}
	if s.scaleItemFromStockUnlockedVis(it, active) {
		return nil
	}
	scaleFromCatalog()
	return nil
}

func (s *Store) scaleDishUnlocked(it *MealItem, active map[string]bool, foods []Food) error {
	var batch, k, n float64
	for i := range it.Parts {
		p := &it.Parts[i]
		if strings.TrimSpace(p.Name) == "" {
			continue
		}
		_ = s.scaleItemFromFoodUnlocked(p, active, foods)
		batch += p.Grams
		k += p.Kcal
		n += p.SodiumMg
	}
	// Grouping sets: total grams = sum of parts (full portion). Scale down only when eaten g
	// is explicitly below batch (leftovers / partial plate).
	factor := 1.0
	if batch <= 0 {
		it.Grams = 0
		it.Kcal = 0
		it.SodiumMg = 0
		return nil
	}
	eaten := it.Grams
	if eaten <= 0 || eaten >= batch-0.01 {
		it.Grams = batch
		factor = 1.0
	} else {
		factor = eaten / batch
	}
	it.Kcal = k * factor
	it.SodiumMg = n * factor
	return nil
}

func scaleItemFromFoodWithCatalog(it *MealItem, catalog []Food, byAlias map[string]Food) error {
	if applyOneOffMealItem(it) {
		return nil
	}
	if len(it.Parts) > 0 {
		return scaleDishWithCatalog(it, catalog, byAlias)
	}
	if it.Grams <= 0 {
		return nil
	}
	f, ok := foodForMealLine(it.Name, catalog, byAlias)
	if !ok || f == nil {
		return nil
	}
	if it.FoodID == "" {
		link := false
		if byAlias != nil {
			if _, has := byAlias[normalizeFoodAlias(it.Name)]; has {
				link = true
			}
		}
		if !link {
			if _, okStrict := UniqueStrictFoodMatch(catalog, it.Name); okStrict {
				link = true
			}
		}
		if link {
			it.FoodID = f.ID
		}
	}
	if strings.TrimSpace(it.Name) == "" {
		it.Name = f.Name
	}
	kcal100, sod100 := nutrientsForMealItem(it, f)
	applyCatalogMacrosToItem(it, f, kcal100, sod100)
	return nil
}

func applyCatalogMacrosToItem(it *MealItem, f *Food, kcal100, sod100 *float64) {
	if kcal100 != nil && (it.Kcal == 0 || stalePer100KcalLine(it, *kcal100)) {
		it.Kcal = mealItemKcalFromFood(it, f, kcal100)
	}
	if sod100 != nil && it.SodiumMg == 0 {
		it.SodiumMg = *sod100 * nutritionGramsForItem(it, f) / 100
	}
}

// applyCatalogMacrosToItemForce overwrites line macros from catalog (import / repair).
func applyCatalogMacrosToItemForce(it *MealItem, f *Food, kcal100, sod100 *float64) {
	if kcal100 != nil {
		it.Kcal = mealItemKcalFromFood(it, f, kcal100)
	}
	if sod100 != nil {
		it.SodiumMg = *sod100 * nutritionGramsForItem(it, f) / 100
	}
	if strings.TrimSpace(it.FoodID) == "" && strings.TrimSpace(it.StockLotID) == "" {
		applyMealItemNoteMacros(it)
	}
}

func scaleDishWithCatalog(it *MealItem, catalog []Food, byAlias map[string]Food) error {
	var batch, k, n float64
	for i := range it.Parts {
		p := &it.Parts[i]
		if strings.TrimSpace(p.Name) == "" {
			continue
		}
		_ = scaleItemFromFoodWithCatalog(p, catalog, byAlias)
		batch += p.Grams
		k += p.Kcal
		n += p.SodiumMg
	}
	factor := 1.0
	if batch <= 0 {
		it.Grams = 0
		it.Kcal = 0
		it.SodiumMg = 0
		return nil
	}
	eaten := it.Grams
	if eaten <= 0 || eaten >= batch-0.01 {
		it.Grams = batch
		factor = 1.0
	} else {
		factor = eaten / batch
	}
	it.Kcal = k * factor
	it.SodiumMg = n * factor
	return nil
}

type sqlExec interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func insertWeighInUser(exec sqlExec, userID string, w WeighIn) error {
	applyWeighInConditions(&w)
	var rhr any
	if w.RHRBpm != nil {
		rhr = *w.RHRBpm
	}
	_, err := exec.Exec(`INSERT INTO weigh_ins (user_id, id, date, kg, rhr_bpm, note, protocol, kg_raw, post_bm, pre_coffee, pre_food)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		userID, w.ID, w.Date, w.Kg, rhr, w.Note, boolInt(w.Protocol), w.KgRaw, boolInt(w.PostBM), boolInt(w.PreCoffee), boolInt(w.PreFood))
	return err
}

func execFoodUpdate(exec sqlExec, userID string, f Food) error {
	prepareFoodForWrite(&f)
	_, err := exec.Exec(`UPDATE foods SET name=?, kcal_per_100g=?, sodium_mg_per_100g=?, notes=?,
		energy_kj_per_100g=?, fat_g_per_100g=?, saturates_g_per_100g=?, carbs_g_per_100g=?, sugars_g_per_100g=?, protein_g_per_100g=?, salt_g_per_100g=?,
		label_grams=?, label_kcal=?, label_sodium_mg=?, variants_json=?, edible_fraction=?, kind=?
		WHERE user_id = ? AND id=?`,
		f.Name, nullFloat(f.KcalPer100g), nullFloat(f.SodiumMgPer100g), f.Notes,
		nullFloat(f.EnergyKjPer100g), nullFloat(f.FatGPer100g), nullFloat(f.SaturatesGPer100g),
		nullFloat(f.CarbsGPer100g), nullFloat(f.SugarsGPer100g), nullFloat(f.ProteinGPer100g), nullFloat(f.SaltGPer100g),
		nullFloat(f.LabelGrams), nullFloat(f.LabelKcal), nullFloat(f.LabelSodiumMg), encodeFoodVariantsJSON(f.Variants),
		nullFloat(f.EdibleFraction), f.Kind,
		userID, f.ID)
	return err
}

func insertFoodUser(exec sqlExec, userID string, f Food) error {
	NormalizeFoodLabel(&f)
	prepareFoodForWrite(&f)
	_, err := exec.Exec(`INSERT INTO foods (user_id, id, name, kcal_per_100g, sodium_mg_per_100g, notes,
		energy_kj_per_100g, fat_g_per_100g, saturates_g_per_100g, carbs_g_per_100g, sugars_g_per_100g, protein_g_per_100g, salt_g_per_100g,
		label_grams, label_kcal, label_sodium_mg, variants_json, edible_fraction, kind)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		userID, f.ID, f.Name, nullFloat(f.KcalPer100g), nullFloat(f.SodiumMgPer100g), f.Notes,
		nullFloat(f.EnergyKjPer100g), nullFloat(f.FatGPer100g), nullFloat(f.SaturatesGPer100g),
		nullFloat(f.CarbsGPer100g), nullFloat(f.SugarsGPer100g), nullFloat(f.ProteinGPer100g), nullFloat(f.SaltGPer100g),
		nullFloat(f.LabelGrams), nullFloat(f.LabelKcal), nullFloat(f.LabelSodiumMg), encodeFoodVariantsJSON(f.Variants),
		nullFloat(f.EdibleFraction), f.Kind)
	return err
}

func insertStockLotUser(exec sqlExec, userID string, lot StockLot) error {
	items := encodeMealItemsJSON(lot.Items)
	active := 0
	if stockLotIsActive(lot) {
		active = 1
	}
	_, err := exec.Exec(`INSERT INTO stock_lots (user_id, id, name, prepared_date, batch_grams, remaining_grams, active, items_json, notes, kcal_per_100g, sodium_mg_per_100g)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		userID, lot.ID, lot.Name, nullStr(lot.PreparedDate), lot.BatchGrams, lot.RemainingGrams, active,
		string(items), lot.Notes, nullFloat(lot.KcalPer100g), nullFloat(lot.SodiumMgPer100g))
	return err
}
