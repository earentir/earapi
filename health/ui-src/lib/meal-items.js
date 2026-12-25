import { SLOTS } from "./constants.js";
import { state, emptyItem } from "./state.js";

export function itemHasParts(it) {
  return !!(it?.is_set || (it?.parts && it.parts.length > 0));
}

export function itemIsLoose(it) {
  return (it?.name || "").trim() && !itemHasParts(it);
}

export function setsInSlot(slot, excludeIdx) {
  return (state.mealDraft[slot]?.items || [])
    .map((it, j) => ({ it, j }))
    .filter(({ it, j }) => j !== excludeIdx && itemHasParts(it));
}

/** Other set names in this slot matching query (set header name field only). */
export function setNameSuggestions(slot, excludeIdx, query, limit = 10) {
  const q = (query || "").trim().toLowerCase();
  if (!q) return [];
  const seen = new Set();
  const out = [];
  for (const { it } of setsInSlot(slot, excludeIdx)) {
    const name = (it?.name || "").trim();
    if (!name || seen.has(name.toLowerCase())) continue;
    if (!name.toLowerCase().includes(q)) continue;
    seen.add(name.toLowerCase());
    out.push(name);
    if (out.length >= limit) return out;
  }
  return out;
}

export function loosePeersInSlot(slot, excludeIdx) {
  return (state.mealDraft[slot]?.items || [])
    .map((it, j) => ({ it, j }))
    .filter(({ it, j }) => j !== excludeIdx && itemIsLoose(it));
}

export function partRowIsBlank(p) {
  return !(p?.name || "").trim() && !(Number(p?.grams) > 0);
}

export function draftItemIsBlank(it) {
  if (it?.one_off && Number(it.kcal) > 0) return false;
  return !itemHasParts(it)
    && !(it?.name || "").trim()
    && !(Number(it?.grams) > 0)
    && !(Number(it?.count) > 0);
}

function insertDraftItemIntoSlot(toSlot, it) {
  const dest = state.mealDraft[toSlot];
  if (!dest) return;
  if (!dest.items) dest.items = [];
  let insertAt = dest.items.length;
  while (insertAt > 0 && draftItemIsBlank(dest.items[insertAt - 1])) insertAt--;
  dest.items.splice(insertAt, 0, it);
}

function takeDraftItem(fromSlot, idx) {
  if (!SLOTS.includes(fromSlot)) return null;
  const fromItems = state.mealDraft[fromSlot]?.items;
  if (!fromItems) return null;
  const it = fromItems[idx];
  if (!it || draftItemIsBlank(it)) return null;
  return { fromItems, it };
}

/** Copy a top-level item or set onto another lunch / dinner / snack. */
export function copyDraftItemToSlot(fromSlot, idx, toSlot) {
  if (!SLOTS.includes(toSlot) || fromSlot === toSlot) return;
  const taken = takeDraftItem(fromSlot, idx);
  if (!taken) return;
  insertDraftItemIntoSlot(toSlot, cloneDraftItem(taken.it));
}

/** Move a top-level item or set between lunch / dinner / snack. */
export function moveDraftItemToSlot(fromSlot, idx, toSlot) {
  if (!SLOTS.includes(toSlot) || fromSlot === toSlot) return;
  const taken = takeDraftItem(fromSlot, idx);
  if (!taken) return;
  const moved = cloneDraftItem(taken.it);
  taken.fromItems.splice(idx, 1);
  if (!taken.fromItems.length) taken.fromItems.push(emptyItem());
  insertDraftItemIntoSlot(toSlot, moved);
}

export function pruneBlankSetParts(it) {
  if (!it?.parts?.length) return;
  it.parts = it.parts.filter((p) => !partRowIsBlank(p));
}

export function setPartStats(set) {
  const parts = (set?.parts || []).filter((p) => !partRowIsBlank(p));
  const grams = parts.reduce((s, p) => s + (Number(p.grams) || 0), 0);
  return { count: parts.length, grams };
}

export function recomputeSetGrams(set, keepPartial) {
  if (!set?.parts?.length) return;
  const { grams: g } = setPartStats(set);
  if (g <= 0) return;
  const eaten = Number(set.grams) || 0;
  if (!keepPartial || eaten <= 0 || eaten >= g - 0.01) {
    set.grams = g;
  }
}

/** Meal editor: set header grams = sum of parts before save/compute. */
export function syncAllSetGramsInDraft(mealDraft) {
  if (!mealDraft) return;
  for (const slot of SLOTS) {
    const walk = (it) => {
      if (itemHasParts(it)) {
        recomputeSetGrams(it);
        (it.parts || []).forEach(walk);
      }
    };
    (mealDraft[slot]?.items || []).forEach(walk);
  }
}

export function cloneDraftItem(it) {
  const parts = Array.isArray(it.parts) ? it.parts.map(cloneDraftItem) : undefined;
  const isSet = !!it.is_set || (parts && parts.length > 0 && !it.stock_lot_id);
  const foodID = it.food_id ?? it.foodId ?? "";
  return {
    name: it.name || "",
    grams: it.grams != null && it.grams !== "" ? it.grams : "",
    count: it.count != null && it.count !== "" ? it.count : "",
    food_id: foodID ? String(foodID) : "",
    cut: it.cut || "",
    prep: it.prep || "",
    stock_lot_id: it.stock_lot_id || "",
    kcal: it.kcal != null ? it.kcal : "",
    sodium_mg: it.sodium_mg != null ? it.sodium_mg : "",
    kcal_per_100g: foodID ? "" : (it.kcal_per_100g ?? ""),
    sodium_mg_per_100g: foodID ? "" : (it.sodium_mg_per_100g ?? ""),
    one_off: !!it.one_off,
    note: it.note || "",
    is_set: isSet,
    parts,
  };
}

export function absorbIntoSet(slot, setIdx, fromIdx) {
  const items = state.mealDraft[slot]?.items;
  if (!items || setIdx === fromIdx) return;
  const set = items[setIdx];
  const src = items[fromIdx];
  if (!itemHasParts(set) || !itemIsLoose(src)) return;
  const part = cloneDraftItem(src);
  part.parts = undefined;
  const onlyBlank = set.parts.length === 1 && !(set.parts[0].name || "").trim();
  if (onlyBlank) set.parts = [part];
  else set.parts.push(part);
  recomputeSetGrams(set);
  items.splice(fromIdx, 1);
}

export function ejectPartFromSet(slot, setIdx, partIdx) {
  const items = state.mealDraft[slot]?.items;
  const set = items?.[setIdx];
  if (!set?.parts?.[partIdx]) return;
  if (slot === "stock") {
    set.parts.splice(partIdx, 1);
    if (!set.parts.length) set.parts.push(emptyItem());
    recomputeSetGrams(set);
    return;
  }
  const loose = cloneDraftItem(set.parts[partIdx]);
  loose.parts = undefined;
  set.parts.splice(partIdx, 1);
  recomputeSetGrams(set);
  items.splice(setIdx + 1, 0, loose);
}
