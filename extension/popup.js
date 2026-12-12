const BASE = "https://app.lamdis.ai";
const $ = (id) => document.getElementById(id);
const say = (t, cls) => { const m = $("msg"); m.textContent = t; m.className = "msg " + (cls || ""); };

async function api(path, key, body) {
  const r = await fetch(BASE + path, {
    method: body ? "POST" : "GET",
    headers: Object.assign({ Authorization: "Bearer " + key }, body ? { "content-type": "application/json" } : {}),
    body: body ? JSON.stringify(body) : undefined,
  });
  const d = await r.json().catch(() => ({ error: "HTTP " + r.status }));
  if (!r.ok && !d.error) d.error = "HTTP " + r.status;
  return d;
}

// Runs in the page (every frame): describe each fillable box.
function collect() {
  const out = [];
  const visible = (el) => { const r = el.getBoundingClientRect(); const s = getComputedStyle(el); return r.width > 0 && r.height > 0 && s.visibility !== "hidden" && s.display !== "none"; };
  const labelFor = (el) => {
    if (el.id) { const l = document.querySelector('label[for="' + CSS.escape(el.id) + '"]'); if (l) return l.innerText.trim(); }
    const wrap = el.closest("label"); if (wrap) return wrap.innerText.trim();
    const by = el.getAttribute("aria-labelledby"); if (by) { const t = by.split(/\s+/).map((i) => document.getElementById(i)).filter(Boolean).map((e) => e.innerText).join(" "); if (t.trim()) return t.trim(); }
    if (el.getAttribute("aria-label")) return el.getAttribute("aria-label");
    const cell = el.closest("td,th,div,li,p"); if (cell) { let p = cell.previousElementSibling; for (let i = 0; i < 2 && p; i++, p = p.previousElementSibling) { const t = (p.innerText || "").trim(); if (t && t.length < 120) return t; } }
    return el.title || el.placeholder || el.name || "";
  };
  let n = 0;
  document.querySelectorAll("input,select,textarea").forEach((el) => {
    const t = (el.type || "").toLowerCase();
    if (["hidden", "submit", "button", "reset", "image", "file", "password", "checkbox", "radio"].includes(t) || el.disabled || el.readOnly || !visible(el)) return;
    const id = el.dataset.lamdisFill || ("lf" + Date.now().toString(36) + (n++));
    el.dataset.lamdisFill = id;
    const fs = el.closest("fieldset"); const legend = fs && fs.querySelector("legend");
    out.push({ id, label: labelFor(el).slice(0, 160), name: el.name || el.id || "", type: el.tagName === "SELECT" ? "select" : (el.tagName === "TEXTAREA" ? "textarea" : t || "text"),
      placeholder: el.placeholder || "", options: el.tagName === "SELECT" ? Array.from(el.options).map((o) => o.text.trim()).filter(Boolean).slice(0, 200) : [], section: legend ? legend.innerText.trim().slice(0, 80) : "" });
  });
  return out;
}

// Runs in the page: put the values in and mark them. Never submits.
function apply(values) {
  let done = 0;
  const setNative = (el, v) => { const proto = el.tagName === "TEXTAREA" ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype; const d = Object.getOwnPropertyDescriptor(proto, "value"); d && d.set ? d.set.call(el, v) : (el.value = v); };
  values.forEach(({ id, value }) => {
    const el = document.querySelector('[data-lamdis-fill="' + CSS.escape(id) + '"]'); if (!el) return;
    if (el.tagName === "SELECT") { const o = Array.from(el.options).find((x) => x.text.trim() === value); if (!o) return; el.value = o.value; }
    else setNative(el, value);
    el.dispatchEvent(new Event("input", { bubbles: true })); el.dispatchEvent(new Event("change", { bubbles: true })); el.dispatchEvent(new Event("blur", { bubbles: true }));
    el.style.outline = "2px solid #FFB22E"; el.style.background = "#FFF5E2"; el.title = "Filled by Lamdis from the record. Check it.";
    done++;
  });
  return done;
}

async function init() {
  const { key } = await chrome.storage.local.get("key");
  if (!key) { $("connect").hidden = false; return; }
  $("ready").hidden = false;
  const d = await api("/app/api/fill/records", key);
  if (d.error) { say(d.error.includes("sign in") || d.error.includes("start") ? "This key no longer works. Disconnect and paste a new one." : d.error, "err"); return; }
  const sel = $("rec");
  if (!d.records.length) { sel.innerHTML = "<option>No open records yet</option>"; $("fill").disabled = true; return; }
  sel.innerHTML = d.records.map((r) => `<option value="${r.ref}">${r.desk}: ${r.title.replace(/</g, "&lt;")} (${r.values} values)</option>`).join("");
  const { last } = await chrome.storage.local.get("last"); if (last && d.records.some((r) => r.ref === last)) sel.value = last;
}

$("save").onclick = async () => {
  const k = $("key").value.trim();
  if (!k.startsWith("lx.")) { alert("That does not look like a Lamdis connection key."); return; }
  const d = await api("/app/api/fill/records", k);
  if (d.error) { alert("That key did not work: " + d.error); return; }
  await chrome.storage.local.set({ key: k }); location.reload();
};
$("forget").onclick = async (e) => { e.preventDefault(); await chrome.storage.local.remove(["key", "last"]); location.reload(); };
$("fill").onclick = async () => {
  const { key } = await chrome.storage.local.get("key");
  const ref = $("rec").value; await chrome.storage.local.set({ last: ref });
  const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
  $("fill").disabled = true; say("Reading the form…");
  try {
    const frames = await chrome.scripting.executeScript({ target: { tabId: tab.id, allFrames: true }, func: collect });
    const fields = frames.flatMap((f) => f.result || []);
    if (!fields.length) { say("No fillable boxes on this page.", "err"); return; }
    say(`Matching ${fields.length} boxes to the record…`);
    const d = await api("/app/api/fill", key, { ref, fields, page: (tab.title || "") + " " + (tab.url || "") });
    if (d.error) { say(d.error, "err"); return; }
    const res = await chrome.scripting.executeScript({ target: { tabId: tab.id, allFrames: true }, func: apply, args: [d.values] });
    const n = res.reduce((a, f) => a + (f.result || 0), 0);
    say(`Filled ${n} of ${fields.length} boxes from the record, highlighted in yellow.\nThe rest are not in the record. Check everything before you submit.`, "ok");
  } catch (e) { say("Could not fill this page: " + e.message, "err"); }
  finally { $("fill").disabled = false; }
};
// Runs in the page (every frame): the words a person can see.
function pageText() { return (document.body && document.body.innerText || "").slice(0, 30000); }

$("quote").onclick = async () => {
  const { key } = await chrome.storage.local.get("key");
  const ref = $("rec").value; await chrome.storage.local.set({ last: ref });
  if (!ref.startsWith("rec:")) { say("Quotes are saved to desk records. Pick a quote request or submission.", "err"); return; }
  const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
  $("quote").disabled = true; say("Reading the quote…");
  try {
    const frames = await chrome.scripting.executeScript({ target: { tabId: tab.id, allFrames: true }, func: pageText });
    const text = frames.map((f) => f.result || "").join("\n").slice(0, 60000);
    const d = await api("/app/api/fill/quote", key, { ref, page: tab.title || "", url: tab.url || "", text });
    if (d.error) { say(d.error, "err"); return; }
    const q = d.quote;
    say(`Saved: ${q.carrier} ${q.premium}${q.term ? " " + q.term : ""}${q.number ? " (quote " + q.number + ")" : ""}.\n${d.quotes} quote${d.quotes === 1 ? "" : "s"} on this record. Compare them and send the client their options in Lamdis.`, "ok");
  } catch (e) { say("Could not read this page: " + e.message, "err"); }
  finally { $("quote").disabled = false; }
};
init();
