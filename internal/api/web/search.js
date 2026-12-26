(function () {
  "use strict";

  const app = document.getElementById("app");
  if (!app) return;

  // --- DOM & URL safety helpers (createElement + textContent only) ---

  function el(tag, attrs, children) {
    const node = document.createElement(tag);
    if (attrs) {
      for (const [k, v] of Object.entries(attrs)) {
        if (v === null || v === undefined || v === false) continue;
        if (k === "class") {
          node.className = v;
        } else if (k === "text") {
          node.textContent = String(v);
        } else if (k === "dataset" && typeof v === "object") {
          for (const [dk, dv] of Object.entries(v)) {
            if (dv !== null && dv !== undefined) node.dataset[dk] = String(dv);
          }
        } else if (k.startsWith("on") && typeof v === "function") {
          node.addEventListener(k.slice(2), v);
        } else {
          node.setAttribute(k, String(v));
        }
      }
    }
    if (children !== undefined && children !== null) {
      const list = Array.isArray(children) ? children : [children];
      for (const ch of list) {
        if (ch === null || ch === undefined || ch === false) continue;
        if (typeof ch === "string" || typeof ch === "number") {
          node.appendChild(document.createTextNode(String(ch)));
        } else {
          node.appendChild(ch);
        }
      }
    }
    return node;
  }

  function clearNode(node) {
    while (node.firstChild) node.removeChild(node.firstChild);
  }

  // Only allow http: and https: URLs from API responses.
  function safeHref(raw) {
    if (!raw || typeof raw !== "string") return "";
    const trimmed = raw.trim();
    if (!trimmed) return "";
    try {
      const u = new URL(trimmed, window.location.origin);
      if (u.protocol === "https:" || u.protocol === "http:") {
        return u.href;
      }
    } catch (_) {
      return "";
    }
    return "";
  }

  function extLink(href, label) {
    const clean = safeHref(href);
    if (!clean) return null;
    return el("a", {
      href: clean,
      target: "_blank",
      rel: "noopener noreferrer",
      text: label,
    });
  }

  function appHref(params) {
    const sp = new URLSearchParams();
    for (const [k, v] of Object.entries(params)) {
      if (v !== null && v !== undefined && String(v) !== "") {
        sp.set(k, String(v));
      }
    }
    const qs = sp.toString();
    return qs ? "/search?" + qs : "/search";
  }

  function appLink(params, label, extraClass) {
    const href = appHref(params);
    return el("a", {
      href: href,
      class: extraClass || null,
      text: label,
      onclick: function (ev) {
        if (ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey || ev.button !== 0) return;
        ev.preventDefault();
        navigateTo(href, true);
      },
    });
  }

  const SOURCE_LABELS = {
    scriptures: "Scripture",
    verse: "Verse",
    chapter: "Chapter",
    talks: "Conference Talk",
    talk: "Conference Talk",
    manuals: "Manual",
    manual: "Manual",
    books: "Book",
    book: "Book",
    study_aids: "Study Aid",
    study_aid: "Study Aid",
  };

  const MODE_DISPLAY = {
    hybrid: "Best match (hybrid)",
    keyword: "Exact words (keyword)",
    semantic: "By meaning (semantic)",
  };

  const MONTHS = {
    "04": "April",
    "4": "April",
    "10": "October",
  };

  function formatDate(year, month) {
    if (!year) return "";
    const m = MONTHS[String(month || "").trim()] || String(month || "").trim();
    return m ? m + " " + year : String(year);
  }

  // --- Element references ---

  const tabs = Array.from(document.querySelectorAll(".tab[data-tab]"));
  const panels = Array.from(document.querySelectorAll(".tool-panel[data-panel]"));

  const formSearch = document.getElementById("form-search");
  const sQuery = document.getElementById("s-query");
  const sSource = document.getElementById("s-source");
  const sVolume = document.getElementById("s-volume");
  const sBook = document.getElementById("s-book");
  const sSpeaker = document.getElementById("s-speaker");
  const sFromYear = document.getElementById("s-from-year");
  const sToYear = document.getElementById("s-to-year");
  const sCollection = document.getElementById("s-collection");
  const sLimit = document.getElementById("s-limit");
  const sShowScores = document.getElementById("s-show-scores");
  const modeBtns = Array.from(document.querySelectorAll(".seg-btn[data-mode]"));
  const toggleFiltersBtn = document.getElementById("toggle-filters");
  const filterDrawer = document.getElementById("filter-drawer");
  const filterBadge = document.getElementById("filter-badge");
  const clearFiltersBtn = document.getElementById("clear-filters");

  const formReference = document.getElementById("form-reference");
  const rRef = document.getElementById("r-ref");
  const rXrefs = document.getElementById("r-xrefs");
  const rStrongs = document.getElementById("r-strongs");
  const rCleanWrap = document.getElementById("r-clean-wrap");
  const rClean = document.getElementById("r-clean");

  const formRelated = document.getElementById("form-related");
  const relRef = document.getElementById("rel-ref");
  const relHops = document.getElementById("rel-hops");
  const relLimit = document.getElementById("rel-limit");
  const relKinds = Array.from(document.querySelectorAll(".rel-kind"));

  const formCitations = document.getElementById("form-citations");
  const cRef = document.getElementById("c-ref");
  const cLimit = document.getElementById("c-limit");

  const formStrongs = document.getElementById("form-strongs");
  const stInput = document.getElementById("st-input");
  const smodeBtns = Array.from(document.querySelectorAll(".seg-btn[data-smode]"));

  const statusBar = document.getElementById("status-bar");
  const errorBox = document.getElementById("error-box");
  const resultsEl = document.getElementById("results");

  // --- State ---

  let activeTab = "search";
  let searchMode = "hybrid";
  let strongsMode = "define";
  let filterCatalog = null;
  let activeRecord = null; // { type, id } when viewing a record in Reference tab
  let activeRelatedTarget = null; // { type, id } when exploring related for a non-verse record
  let reqSeq = 0;
  let lastSearchData = null;

  // --- UI helpers ---

  function setStatus(text) {
    statusBar.textContent = text || "";
  }

  function clearError() {
    clearNode(errorBox);
    errorBox.classList.add("hidden");
  }

  function showError(message, extraNode) {
    clearNode(errorBox);
    errorBox.appendChild(el("div", { text: message }));
    if (extraNode) errorBox.appendChild(extraNode);
    errorBox.classList.remove("hidden");
  }

  function setActiveTab(name) {
    const valid = ["search", "reference", "related", "citations", "strongs"];
    activeTab = valid.includes(name) ? name : "search";
    for (const btn of tabs) {
      const on = btn.dataset.tab === activeTab;
      btn.classList.toggle("active", on);
      btn.setAttribute("aria-selected", on ? "true" : "false");
    }
    for (const p of panels) {
      p.classList.toggle("hidden", p.dataset.panel !== activeTab);
    }
  }

  function setSearchMode(mode) {
    const valid = ["hybrid", "keyword", "semantic"];
    searchMode = valid.includes(mode) ? mode : "hybrid";
    for (const btn of modeBtns) {
      btn.classList.toggle("active", btn.dataset.mode === searchMode);
    }
  }

  function setStrongsMode(mode) {
    const valid = ["define", "search", "verse"];
    strongsMode = valid.includes(mode) ? mode : "define";
    for (const btn of smodeBtns) {
      btn.classList.toggle("active", btn.dataset.smode === strongsMode);
    }
    if (strongsMode === "define") {
      stInput.placeholder = "e.g. G26 or H7225";
    } else if (strongsMode === "search") {
      stInput.placeholder = "English word or transliteration, e.g. love, charity, agape";
    } else {
      stInput.placeholder = "KJV verse or range, e.g. John 3:16 or Psalm 23:1-3";
    }
  }

  function countActiveFilters() {
    let n = 0;
    if (sSource.value) n++;
    if (sVolume.value) n++;
    if (sBook.value) n++;
    if (sSpeaker.value.trim()) n++;
    if (sFromYear.value.trim()) n++;
    if (sToYear.value.trim()) n++;
    if (sCollection.value) n++;
    if (sLimit.value && sLimit.value !== "20") n++;
    return n;
  }

  function updateFilterBadge() {
    const n = countActiveFilters();
    filterBadge.textContent = String(n);
    filterBadge.classList.toggle("hidden", n === 0);
  }

  function setFiltersOpen(open) {
    filterDrawer.classList.toggle("collapsed", !open);
    toggleFiltersBtn.setAttribute("aria-expanded", open ? "true" : "false");
  }

  function setSelectValue(sel, val) {
    const v = val || "";
    if (v && !Array.from(sel.options).some((o) => o.value === v)) {
      sel.appendChild(el("option", { value: v, text: v }));
    }
    sel.value = v;
  }

  // --- Empty starter hints ---

  function renderStarter(tabName) {
    clearNode(resultsEl);
    setStatus("");
    let prompt = "";
    let examples = [];
    if (tabName === "search") {
      prompt = "Search scriptures, conference talks, manuals, books, and study aids. Try an example:";
      examples = [
        { label: "faith and humility", params: { q: "faith and humility" } },
        { label: "grace in Book of Mormon", params: { q: "grace", volume: "bofm" } },
        { label: "talks by Bednar (2020-2026)", params: { q: "covenant", speaker: "Bednar", from_year: "2020", to_year: "2026" } },
        { label: "exact words: still small voice", params: { q: "still small voice", mode: "keyword" } },
      ];
    } else if (tabName === "reference") {
      prompt = "Look up a verse, a verse range, or a full chapter, with optional cross-references and Greek/Hebrew words:";
      examples = [
        { label: "1 Nephi 3:7", params: { tab: "reference", ref: "1 Nephi 3:7", cross_refs: "1" } },
        { label: "John 3:16 (with Greek words)", params: { tab: "reference", ref: "John 3:16", cross_refs: "1", strongs: "1" } },
        { label: "D&C 93:24-30", params: { tab: "reference", ref: "D&C 93:24-30" } },
      ];
    } else if (tabName === "related") {
      prompt = "Explore passages linked through scripture footnotes, study aids, and conference talk citations:";
      examples = [
        { label: "Ether 12:27 (1 step)", params: { tab: "related", ref: "Ether 12:27" } },
        { label: "Ether 12:27 (2 steps)", params: { tab: "related", ref: "Ether 12:27", hops: "2" } },
      ];
    } else if (tabName === "citations") {
      prompt = "See which general conference talks and discourses cited a verse (via the BYU Scripture Citation Index):";
      examples = [
        { label: "Ether 12:27", params: { tab: "citations", ref: "Ether 12:27" } },
        { label: "John 3:16", params: { tab: "citations", ref: "John 3:16" } },
      ];
    } else if (tabName === "strongs") {
      prompt = "Look up Greek and Hebrew words in Strong's concordance by number, English word, or KJV verse:";
      examples = [
        { label: "G26 (agape)", params: { tab: "strongs", smode: "define", q: "G26" } },
        { label: "Word: love", params: { tab: "strongs", smode: "search", q: "love" } },
        { label: "KJV verse: John 3:16", params: { tab: "strongs", smode: "verse", q: "John 3:16" } },
      ];
    }
    const chips = el("div", { class: "starter-examples" });
    for (const ex of examples) {
      chips.appendChild(appLink(ex.params, ex.label, "example-chip"));
    }
    resultsEl.appendChild(
      el("div", { class: "panel muted" }, [
        el("div", { text: prompt }),
        chips,
      ])
    );
  }

  // --- API helper ---

  async function apiGet(path, params) {
    const sp = new URLSearchParams();
    if (params) {
      for (const [k, v] of Object.entries(params)) {
        if (v !== null && v !== undefined && String(v) !== "") {
          sp.set(k, String(v));
        }
      }
    }
    const url = sp.toString() ? path + "?" + sp.toString() : path;
    let resp;
    try {
      resp = await fetch(url, {
        method: "GET",
        credentials: "same-origin",
        headers: {
          "X-Requested-With": "gospel-search",
          Accept: "application/json",
        },
      });
    } catch (_) {
      throw { kind: "network", message: "Could not reach the server. Check your connection and try again." };
    }

    if (resp.status === 401) {
      throw { kind: "auth", message: "Your sign-in session expired." };
    }
    if (resp.status === 429) {
      const retry = resp.headers.get("Retry-After");
      const msg = retry
        ? "Too many searches in a short time. Wait " + retry + " seconds and try again."
        : "Too many searches in a short time. Wait a moment and try again.";
      throw { kind: "rate", message: msg };
    }
    if (!resp.ok) {
      let detail = "";
      try {
        detail = (await resp.text()).trim();
      } catch (_) {
        detail = "";
      }
      throw { kind: "http", status: resp.status, message: detail || "Request failed (" + resp.status + ")." };
    }
    return await resp.json();
  }

  function handleApiError(err) {
    setStatus("");
    clearNode(resultsEl);
    if (err && err.kind === "auth") {
      const link = el("p", { class: "gate-actions" }, [
        el("a", {
          class: "btn primary sm",
          href: "/auth/google/login?next=" + encodeURIComponent(window.location.pathname + window.location.search),
          text: "Sign in with Google",
        }),
      ]);
      showError(err.message, link);
      return;
    }
    showError((err && err.message) || "Something went wrong.");
  }

  // --- Filter catalog (non-blocking: preserves any user selection or URL value) ---

  function populateBooks(volumeSlug) {
    const prev = sBook.value;
    clearNode(sBook);
    sBook.appendChild(el("option", { value: "", text: "Any book" }));
    if (!filterCatalog || !filterCatalog.scriptures || !Array.isArray(filterCatalog.scriptures.volumes)) {
      if (prev) setSelectValue(sBook, prev);
      return;
    }
    let kept = false;
    const vols = filterCatalog.scriptures.volumes;
    if (volumeSlug) {
      const found = vols.find((v) => v.slug === volumeSlug);
      if (found && Array.isArray(found.books)) {
        for (const b of found.books) {
          const label = b.verses ? b.name + " (" + b.verses + ")" : b.name;
          sBook.appendChild(el("option", { value: b.slug, text: label }));
          if (b.slug === prev) kept = true;
        }
      }
    } else {
      for (const v of vols) {
        if (!Array.isArray(v.books) || v.books.length === 0) continue;
        const grp = el("optgroup", { label: v.name });
        for (const b of v.books) {
          grp.appendChild(el("option", { value: b.slug, text: b.name }));
          if (b.slug === prev) kept = true;
        }
        sBook.appendChild(grp);
      }
    }
    if (kept) {
      sBook.value = prev;
    } else if (prev && !volumeSlug) {
      setSelectValue(sBook, prev);
    } else {
      sBook.value = "";
    }
  }

  function populateCatalog(cat) {
    filterCatalog = cat;
    const prevVol = sVolume.value;
    const prevColl = sCollection.value;

    clearNode(sVolume);
    sVolume.appendChild(el("option", { value: "", text: "Any volume" }));
    if (cat && cat.scriptures && Array.isArray(cat.scriptures.volumes)) {
      for (const v of cat.scriptures.volumes) {
        sVolume.appendChild(el("option", { value: v.slug, text: v.name }));
      }
    }
    setSelectValue(sVolume, prevVol);
    populateBooks(sVolume.value);

    clearNode(sCollection);
    sCollection.appendChild(el("option", { value: "", text: "Any collection" }));
    if (cat && cat.collections) {
      const groups = [
        ["Manuals", cat.collections.manuals],
        ["Books", cat.collections.books],
        ["Study aids", cat.collections.study_aids],
      ];
      for (const [label, items] of groups) {
        if (!Array.isArray(items) || items.length === 0) continue;
        const grp = el("optgroup", { label: label });
        for (const item of items) {
          const name = item.name || item.slug;
          const text = item.entries ? name + " (" + item.entries + ")" : name;
          grp.appendChild(el("option", { value: item.slug, text: text }));
        }
        sCollection.appendChild(grp);
      }
    }
    setSelectValue(sCollection, prevColl);

    if (cat && cat.talks) {
      if (cat.talks.min_year) sFromYear.placeholder = String(cat.talks.min_year);
      if (cat.talks.max_year) sToYear.placeholder = String(cat.talks.max_year);
    }
  }

  async function loadFilters() {
    try {
      const cat = await apiGet("/search/api/filters");
      populateCatalog(cat);
    } catch (_) {
      // Non-fatal: search still works without pre-populated dropdowns.
    }
  }

  // --- Renderers ---

  function renderAttribution(text, url) {
    const parts = [text];
    const link = extLink(url, url);
    if (link) {
      parts.push(" ");
      parts.push(link);
    }
    return el("div", { class: "card muted small" }, parts);
  }

  function renderSearchResults(data) {
    lastSearchData = data;
    clearNode(resultsEl);
    const items = Array.isArray(data.results) ? data.results : [];
    const modeKey = data.mode || searchMode;
    const modeLabel = MODE_DISPLAY[modeKey] || modeKey;
    setStatus(items.length + (items.length === 1 ? " result" : " results") + " \u00b7 " + modeLabel);

    if (data.semantic_unavailable) {
      resultsEl.appendChild(
        el("div", {
          class: "panel small muted",
          text: "Showing exact-word matches (search by meaning is not available right now).",
        })
      );
    }

    if (items.length === 0) {
      const emptyKids = [
        el("div", { text: "No passages matched that search. Try fewer words, switch to By meaning, or try an example like \"faith and humility\"." }),
      ];
      if (countActiveFilters() > 0) {
        const actions = el("div", { class: "starter-examples" }, [
          el("button", {
            type: "button",
            class: "btn quiet sm",
            text: "Clear filters and try again",
            onclick: function () {
              clearFiltersBtn.click();
              runSearch(true);
            },
          }),
        ]);
        emptyKids.push(actions);
      }
      resultsEl.appendChild(el("div", { class: "panel muted" }, emptyKids));
      return;
    }

    const showScores = Boolean(sShowScores && sShowScores.checked);
    for (const r of items) {
      const badge = SOURCE_LABELS[r.source_type] || r.source_type || "Result";
      const heading = r.reference || r.title || (badge + " #" + r.source_id);

      const metaParts = [];
      if (r.speaker) metaParts.push(r.speaker);
      const dt = formatDate(r.year, r.month);
      if (dt) metaParts.push(dt);
      if (r.aid_type) metaParts.push(String(r.aid_type).toUpperCase());
      if (showScores && typeof r.score === "number" && r.score > 0) {
        metaParts.push("score " + r.score.toFixed(3));
      }

      const links = [];
      const srcLink = extLink(r.web_url, "Open on ChurchofJesusChrist.org \u2197");
      if (srcLink) links.push(srcLink);

      if (r.source_type === "scriptures" && r.reference) {
        links.push(appLink({ tab: "reference", ref: r.reference }, "Open verse"));
        links.push(appLink({ tab: "related", ref: r.reference }, "Related"));
        links.push(appLink({ tab: "citations", ref: r.reference }, "Citations"));
      } else if (r.source_type && r.source_id) {
        links.push(appLink({ tab: "reference", type: r.source_type, id: r.source_id, clean: "1" }, "Read full text"));
        if (r.source_type === "talks" || r.source_type === "manuals" || r.source_type === "study_aids") {
          links.push(appLink({ tab: "related", type: r.source_type, id: r.source_id }, "Related"));
        }
      }

      const displaySnippet = r.excerpt || r.snippet;
      const card = el("article", { class: "card" }, [
        el("div", { class: "card-head" }, [
          el("span", { class: "pill", text: badge }),
          el("span", { class: "card-title", text: heading }),
        ]),
        metaParts.length ? el("div", { class: "card-meta", text: metaParts.join(" \u00b7 ") }) : null,
        displaySnippet ? el("p", { class: "card-body", text: displaySnippet }) : null,
        links.length ? el("div", { class: "card-links" }, links) : null,
      ]);
      resultsEl.appendChild(card);
    }
  }

  function renderWordChips(words) {
    if (!Array.isArray(words) || words.length === 0) return null;
    const wrap = el("div", { class: "word-chips" });
    for (const w of words) {
      const numsRow = el("div", { class: "w-nums" });
      const nums = Array.isArray(w.numbers) ? w.numbers : [];
      for (const n of nums) {
        numsRow.appendChild(appLink({ tab: "strongs", smode: "define", q: n }, n));
      }
      const glosses = [];
      if (Array.isArray(w.lexicon)) {
        for (const lex of w.lexicon) {
          if (lex.gloss) glosses.push(lex.gloss);
        }
      }
      wrap.appendChild(
        el("div", { class: "word-chip" }, [
          el("span", { class: "w-text", text: w.word || "" }),
          nums.length ? numsRow : null,
          glosses.length ? el("span", { class: "w-gloss", text: glosses.join("; ") }) : null,
        ])
      );
    }
    return wrap;
  }

  function renderReferenceResult(data) {
    clearNode(resultsEl);

    // Case A: scripture verses
    if (Array.isArray(data.verses)) {
      const count = data.verses.length;
      setStatus(count + (count === 1 ? " verse" : " verses") + (data.reference_query ? " for " + data.reference_query : ""));

      for (const v of data.verses) {
        const links = [];
        const web = extLink(v.web_url, "Open on ChurchofJesusChrist.org \u2197");
        if (web) links.push(web);
        links.push(appLink({ tab: "related", ref: v.reference }, "Related"));
        links.push(appLink({ tab: "citations", ref: v.reference }, "Who cited it"));
        if (v.volume === "ot" || v.volume === "nt") {
          links.push(appLink({ tab: "strongs", smode: "verse", q: v.reference }, "Greek & Hebrew"));
        }

        const verseWords = data.strongs && data.strongs[String(v.verse)];
        resultsEl.appendChild(
          el("article", { class: "card" }, [
            el("div", { class: "card-head" }, [
              el("span", { class: "pill", text: "Scripture" }),
              el("span", { class: "card-title", text: v.reference }),
            ]),
            el("p", { class: "card-body", text: v.text }),
            renderWordChips(verseWords),
            el("div", { class: "card-links" }, links),
          ])
        );
      }

      if (Array.isArray(data.cross_references)) {
        const xrefCard = el("section", { class: "card" }, [
          el("div", { class: "card-head" }, [
            el("span", { class: "pill", text: "Cross-references" }),
            el("span", { class: "card-title", text: data.cross_references.length + " linked passages" }),
          ]),
        ]);
        if (data.cross_references.length === 0) {
          xrefCard.appendChild(el("p", { class: "muted small", text: "No footnote cross-references recorded for this passage." }));
        } else {
          const list = el("div", { class: "card-links" });
          for (const x of data.cross_references) {
            const isAid = x.reference_type === "tg" || x.reference_type === "bd" || x.reference_type === "gs" || x.reference_type === "jst";
            if (isAid) {
              list.appendChild(appLink({ tab: "search", q: x.reference, sources: "study_aids" }, x.reference));
            } else {
              list.appendChild(appLink({ tab: "reference", ref: x.reference }, x.reference));
            }
          }
          xrefCard.appendChild(list);
        }
        resultsEl.appendChild(xrefCard);
      }

      if (data.strongs_note) {
        resultsEl.appendChild(el("div", { class: "card muted small", text: data.strongs_note }));
      }
      if (data.strongs_source) {
        resultsEl.appendChild(renderAttribution(data.strongs_source));
      }
      return;
    }

    // Case B: scripture chapter
    if (data.chapter) {
      const ch = data.chapter;
      const title = ch.title || data.reference_query || (ch.book + " " + ch.chapter);
      setStatus("Chapter: " + title);
      const links = [];
      const web = extLink(ch.web_url, "Open on ChurchofJesusChrist.org \u2197");
      if (web) links.push(web);
      if (data.reference_query) {
        links.push(appLink({ tab: "related", ref: data.reference_query }, "Related"));
      }
      resultsEl.appendChild(
        el("article", { class: "card" }, [
          el("div", { class: "card-head" }, [
            el("span", { class: "pill", text: "Chapter" }),
            el("span", { class: "card-title", text: title }),
          ]),
          el("div", { class: "prose", text: ch.full_content || "" }),
          links.length ? el("div", { class: "card-links" }, links) : null,
        ])
      );
      return;
    }

    // Case C: direct record by type + id (talks, manuals, books, study_aids, scriptures)
    const badge = SOURCE_LABELS[data.source_type] || data.source_type || "Record";
    const title = data.reference || data.title || (badge + " #" + data.id);
    const metaParts = [];
    if (data.speaker) metaParts.push(data.speaker);
    const dt = formatDate(data.year, data.month);
    if (dt) metaParts.push(dt);
    if (data.collection) metaParts.push(data.collection);
    if (data.section) metaParts.push("section " + data.section);
    if (data.aid_type) metaParts.push(String(data.aid_type).toUpperCase());
    if (data.format === "clean") metaParts.push("clean prose");

    const links = [];
    const web = extLink(data.web_url, "Open on ChurchofJesusChrist.org \u2197");
    if (web) links.push(web);
    if (data.source_type === "talks" || data.source_type === "manuals" || data.source_type === "study_aids") {
      links.push(appLink({ tab: "related", type: data.source_type, id: data.id }, "Related"));
    }
    if (!web) {
      links.push(el("span", { class: "muted small", text: "Included in this library" }));
    }

    setStatus(badge + ": " + title);
    resultsEl.appendChild(
      el("article", { class: "card" }, [
        el("div", { class: "card-head" }, [
          el("span", { class: "pill", text: badge }),
          el("span", { class: "card-title", text: title }),
        ]),
        metaParts.length ? el("div", { class: "card-meta", text: metaParts.join(" \u00b7 ") }) : null,
        el("div", { class: "prose", text: data.content || data.text || "" }),
        links.length ? el("div", { class: "card-links" }, links) : null,
      ])
    );
  }

  function formatVia(via) {
    if (!via) return "";
    const edge = via.edge || "";
    const dir = via.direction || "";
    let phrase = "";
    if (edge === "footnote") {
      phrase = dir === "in" ? "links here in a footnote" : "from its footnote";
    } else if (edge === "talk_cite") {
      phrase = dir === "in" ? "cites this passage" : "cited in this talk";
    } else if (edge === "manual_cite") {
      phrase = dir === "in" ? "cites this passage" : "cited in this manual";
    } else if (edge === "aid_link" || edge === "tg" || edge === "bd" || edge === "gs" || edge === "jst") {
      phrase = "listed in study aid";
    } else {
      phrase = edge ? "linked by " + edge.replace(/_/g, " ") : "linked";
    }
    if (via.through) {
      const t = via.through;
      const name = t.reference || t.title || t.key;
      if (name) phrase += " via " + name;
    }
    return phrase;
  }

  function renderRelatedResults(data) {
    clearNode(resultsEl);
    const items = Array.isArray(data.results) ? data.results : [];
    const hops = data.hops || 1;
    setStatus(items.length + " related " + (items.length === 1 ? "passage" : "passages") + " (" + hops + (hops === 1 ? " step" : " steps") + ")");

    if (items.length === 0) {
      resultsEl.appendChild(el("div", { class: "panel muted", text: "No linked passages found for those settings. Try 2 steps or include more kinds." }));
      return;
    }

    for (const r of items) {
      const badge = SOURCE_LABELS[r.kind] || r.kind || "Passage";
      const heading = r.reference || r.title || r.key;

      const metaParts = [];
      if (r.hops) metaParts.push(r.hops + (r.hops === 1 ? " step" : " steps"));
      if (r.links) metaParts.push(r.links + (r.links === 1 ? " link" : " links"));
      if (r.speaker) metaParts.push(r.speaker);
      const dt = formatDate(r.year, r.month);
      if (dt) metaParts.push(dt);
      const via = formatVia(r.via);
      if (via) metaParts.push(via);

      const links = [];
      const web = extLink(r.web_url, "Open on ChurchofJesusChrist.org \u2197");
      if (web) links.push(web);

      if ((r.kind === "verse" || r.kind === "chapter") && r.reference) {
        links.push(appLink({ tab: "reference", ref: r.reference }, "Open " + r.kind));
        links.push(appLink({ tab: "related", ref: r.reference }, "Explore related"));
      } else if (r.id) {
        const typ = r.kind === "talk" ? "talks" : r.kind === "manual" ? "manuals" : r.kind === "study_aid" ? "study_aids" : "";
        if (typ) {
          links.push(appLink({ tab: "reference", type: typ, id: r.id, clean: "1" }, "Read full text"));
          links.push(appLink({ tab: "related", type: typ, id: r.id }, "Explore related"));
        }
      }

      const displayText = r.excerpt || r.text;
      resultsEl.appendChild(
        el("article", { class: "card" }, [
          el("div", { class: "card-head" }, [
            el("span", { class: "pill", text: badge }),
            el("span", { class: "card-title", text: heading }),
          ]),
          metaParts.length ? el("div", { class: "card-meta", text: metaParts.join(" \u00b7 ") }) : null,
          displayText ? el("p", { class: "card-body", text: displayText }) : null,
          links.length ? el("div", { class: "card-links" }, links) : null,
        ])
      );
    }

    if (data.source) {
      resultsEl.appendChild(renderAttribution("Source: " + data.source));
    }
  }

  function renderCitationsResults(data) {
    clearNode(resultsEl);
    const items = Array.isArray(data.citations) ? data.citations : [];
    const total = typeof data.count === "number" ? data.count : items.length;
    const unique = typeof data.unique_sources === "number" ? data.unique_sources : items.length;
    let summary = total + (total === 1 ? " citation" : " citations") + " across " + unique + (unique === 1 ? " source" : " sources");
    if (items.length < total) summary += " (showing " + items.length + ")";
    if (data.cached) summary += " \u00b7 cached";
    setStatus(summary);

    if (items.length === 0) {
      resultsEl.appendChild(el("div", { class: "panel muted", text: "No citations found for " + (data.reference || "that reference") + ". Try a well-known verse like Ether 12:27 or John 3:16." }));
    } else {
      for (const c of items) {
        const links = [];
        const byu = extLink(c.index_url, "Open in BYU Citation Index \u2197");
        if (byu) links.push(byu);
        const talk = extLink(c.talk_url, "Open talk on ChurchofJesusChrist.org \u2197");
        if (talk) links.push(talk);

        const meta = [c.speaker, c.reference].filter(Boolean).join(" \u00b7 ");
        resultsEl.appendChild(
          el("article", { class: "card" }, [
            el("div", { class: "card-head" }, [
              el("span", { class: "pill", text: "Citation" }),
              el("span", { class: "card-title", text: c.title || c.reference || "Citation" }),
            ]),
            meta ? el("div", { class: "card-meta", text: meta }) : null,
            links.length ? el("div", { class: "card-links" }, links) : null,
          ])
        );
      }
    }

    if (data.source || data.source_url) {
      resultsEl.appendChild(renderAttribution("Source: " + (data.source || "BYU Scripture Citation Index"), data.source_url));
    }
  }

  function renderStrongsDefine(data) {
    clearNode(resultsEl);
    const e = data.entry || {};
    const lang = e.lang === "hebrew" ? "Hebrew" : e.lang === "greek" ? "Greek" : e.lang || "Strong's";
    const title = [e.number, e.lemma, e.translit ? "(" + e.translit + ")" : ""].filter(Boolean).join(" \u00b7 ");
    setStatus(e.number + " (" + lang + ")");

    const dl = el("dl", { class: "def-grid" });
    const rows = [
      ["STEP gloss", e.step_gloss],
      ["Pronunciation", e.pron],
      ["Strong's definition", e.strongs_def],
      ["KJV usage", e.kjv_def],
      ["Derivation", e.derivation],
      ["STEP definition", e.step_def],
    ];
    for (const [label, val] of rows) {
      if (!val) continue;
      dl.appendChild(el("dt", { text: label }));
      dl.appendChild(el("dd", { text: val }));
    }

    const meta = typeof data.kjv_verses === "number" ? "Appears in " + data.kjv_verses + " KJV verses" : "";
    resultsEl.appendChild(
      el("article", { class: "card" }, [
        el("div", { class: "card-head" }, [
          el("span", { class: "pill", text: lang }),
          el("span", { class: "card-title", text: title }),
        ]),
        meta ? el("div", { class: "card-meta", text: meta }) : null,
        dl,
      ])
    );
    if (data.source) resultsEl.appendChild(renderAttribution(data.source));
  }

  function renderStrongsSearch(data) {
    clearNode(resultsEl);
    const items = Array.isArray(data.results) ? data.results : [];
    setStatus(items.length + " Strong's " + (items.length === 1 ? "entry" : "entries") + ' for "' + (data.word || "") + '"');

    if (items.length === 0) {
      resultsEl.appendChild(el("div", { class: "panel muted", text: "No matching Strong's entries found. Try a simple English word like love, grace, or light." }));
    } else {
      for (const h of items) {
        const lang = h.lang === "hebrew" ? "Hebrew" : h.lang === "greek" ? "Greek" : h.lang || "";
        const heading = [h.lemma, h.translit ? "(" + h.translit + ")" : ""].filter(Boolean).join(" ");
        resultsEl.appendChild(
          el("article", { class: "card" }, [
            el("div", { class: "card-head" }, [
              el("span", { class: "pill", text: h.number }),
              lang ? el("span", { class: "muted small", text: lang }) : null,
              el("span", { class: "card-title", text: heading }),
            ]),
            h.step_gloss ? el("div", { class: "card-meta", text: "Gloss: " + h.step_gloss }) : null,
            h.kjv_def ? el("p", { class: "card-body", text: "KJV usage: " + h.kjv_def }) : null,
            el("div", { class: "card-links" }, [
              appLink({ tab: "strongs", smode: "define", q: h.number }, "Full definition for " + h.number),
            ]),
          ])
        );
      }
    }
    if (data.source) resultsEl.appendChild(renderAttribution(data.source));
  }

  function renderStrongsVerse(data) {
    clearNode(resultsEl);
    const verses = Array.isArray(data.verses) ? data.verses : [];
    setStatus("Greek and Hebrew words for " + verses.length + (verses.length === 1 ? " KJV verse" : " KJV verses"));

    for (const v of verses) {
      const links = [];
      const web = extLink(v.web_url, "Open on ChurchofJesusChrist.org \u2197");
      if (web) links.push(web);
      links.push(appLink({ tab: "reference", ref: v.reference }, "Open verse"));
      links.push(appLink({ tab: "related", ref: v.reference }, "Related"));
      links.push(appLink({ tab: "citations", ref: v.reference }, "Citations"));

      resultsEl.appendChild(
        el("article", { class: "card" }, [
          el("div", { class: "card-head" }, [
            el("span", { class: "pill", text: "KJV Strong's" }),
            el("span", { class: "card-title", text: v.reference }),
          ]),
          el("p", { class: "card-body", text: v.text }),
          renderWordChips(v.words),
          el("div", { class: "card-links" }, links),
        ])
      );
    }
    if (data.source) resultsEl.appendChild(renderAttribution(data.source));
  }

  // --- Execution per tab ---

  async function runSearch(pushURL) {
    const q = sQuery.value.trim();
    if (!q) return;
    const params = { q: q };
    if (searchMode !== "hybrid") params.mode = searchMode;
    if (sSource.value) params.sources = sSource.value;
    if (sVolume.value) params.volume = sVolume.value;
    if (sBook.value) params.book = sBook.value;
    if (sSpeaker.value.trim()) params.speaker = sSpeaker.value.trim();
    if (sFromYear.value.trim()) params.from_year = sFromYear.value.trim();
    if (sToYear.value.trim()) params.to_year = sToYear.value.trim();
    if (sCollection.value) params.collection = sCollection.value;
    if (sLimit.value && sLimit.value !== "20") params.limit = sLimit.value;
    if (sShowScores && sShowScores.checked) params.scores = "1";

    if (pushURL) history.pushState(null, "", appHref(params));

    const mySeq = ++reqSeq;
    clearError();
    setStatus("Searching\u2026");
    try {
      const apiParams = {
        q: q,
        mode: searchMode,
        limit: sLimit.value || "20",
      };
      if (sSource.value) apiParams.sources = sSource.value;
      if (sVolume.value) apiParams.volume = sVolume.value;
      if (sBook.value) apiParams.book = sBook.value;
      if (sSpeaker.value.trim()) apiParams.speaker = sSpeaker.value.trim();
      if (sFromYear.value.trim()) apiParams.from_year = sFromYear.value.trim();
      if (sToYear.value.trim()) apiParams.to_year = sToYear.value.trim();
      if (sCollection.value) apiParams.collection = sCollection.value;
      const data = await apiGet("/search/api/search", apiParams);
      if (mySeq !== reqSeq) return;
      renderSearchResults(data);
    } catch (err) {
      if (mySeq !== reqSeq) return;
      handleApiError(err);
    }
  }

  async function runReference(pushURL) {
    const mySeq = ++reqSeq;
    clearError();

    if (activeRecord) {
      const urlParams = {
        tab: "reference",
        type: activeRecord.type,
        id: activeRecord.id,
        clean: rClean.checked ? "1" : "0",
      };
      if (pushURL) history.pushState(null, "", appHref(urlParams));

      setStatus("Loading text\u2026");
      try {
        const apiParams = { type: activeRecord.type, id: activeRecord.id };
        if (rClean.checked) apiParams.format = "clean";
        const data = await apiGet("/search/api/get", apiParams);
        if (mySeq !== reqSeq) return;
        renderReferenceResult(data);
      } catch (err) {
        if (mySeq !== reqSeq) return;
        handleApiError(err);
      }
      return;
    }

    const ref = rRef.value.trim();
    if (!ref) return;
    const urlParams = { tab: "reference", ref: ref };
    if (rXrefs.checked) urlParams.cross_refs = "1";
    if (rStrongs.checked) urlParams.strongs = "1";
    if (pushURL) history.pushState(null, "", appHref(urlParams));

    setStatus("Looking up " + ref + "\u2026");
    try {
      const apiParams = { reference: ref };
      if (rXrefs.checked) apiParams.cross_refs = "true";
      if (rStrongs.checked) apiParams.strongs = "true";
      const data = await apiGet("/search/api/get", apiParams);
      if (mySeq !== reqSeq) return;
      renderReferenceResult(data);
    } catch (err) {
      if (mySeq !== reqSeq) return;
      handleApiError(err);
    }
  }

  function selectedRelatedKinds() {
    const checked = relKinds.filter((c) => c.checked).map((c) => c.value);
    if (checked.length === 0 || checked.length === relKinds.length) return "";
    return checked.join(",");
  }

  async function runRelated(pushURL) {
    const ref = relRef.value.trim();
    const hops = relHops.value || "1";
    const limit = relLimit.value || "30";
    const kinds = selectedRelatedKinds();

    const apiParams = { hops: hops, limit: limit };
    const urlParams = { tab: "related" };
    if (hops !== "1") urlParams.hops = hops;
    if (limit !== "30") urlParams.limit = limit;
    if (kinds) {
      apiParams.kinds = kinds;
      urlParams.kinds = kinds;
    }

    if (ref) {
      activeRelatedTarget = null;
      apiParams.reference = ref;
      urlParams.ref = ref;
    } else if (activeRelatedTarget) {
      apiParams.type = activeRelatedTarget.type;
      apiParams.id = activeRelatedTarget.id;
      urlParams.type = activeRelatedTarget.type;
      urlParams.id = activeRelatedTarget.id;
    } else {
      return;
    }

    if (pushURL) history.pushState(null, "", appHref(urlParams));

    const mySeq = ++reqSeq;
    clearError();
    setStatus("Finding related passages\u2026");
    try {
      const data = await apiGet("/search/api/related", apiParams);
      if (mySeq !== reqSeq) return;
      renderRelatedResults(data);
    } catch (err) {
      if (mySeq !== reqSeq) return;
      handleApiError(err);
    }
  }

  async function runCitations(pushURL) {
    const ref = cRef.value.trim();
    if (!ref) return;
    const urlParams = { tab: "citations", ref: ref };
    const apiParams = { reference: ref };
    if (cLimit.value) {
      urlParams.limit = cLimit.value;
      apiParams.limit = cLimit.value;
    }
    if (pushURL) history.pushState(null, "", appHref(urlParams));

    const mySeq = ++reqSeq;
    clearError();
    setStatus("Checking BYU Scripture Citation Index\u2026");
    try {
      const data = await apiGet("/search/api/citations", apiParams);
      if (mySeq !== reqSeq) return;
      renderCitationsResults(data);
    } catch (err) {
      if (mySeq !== reqSeq) return;
      handleApiError(err);
    }
  }

  async function runStrongs(pushURL) {
    const val = stInput.value.trim();
    if (!val) return;
    const urlParams = { tab: "strongs", smode: strongsMode, q: val };
    if (pushURL) history.pushState(null, "", appHref(urlParams));

    const mySeq = ++reqSeq;
    clearError();
    setStatus("Looking up Strong's\u2026");
    try {
      if (strongsMode === "define") {
        const data = await apiGet("/search/api/strongs/define", { number: val });
        if (mySeq !== reqSeq) return;
        renderStrongsDefine(data);
      } else if (strongsMode === "search") {
        const data = await apiGet("/search/api/strongs/search", { word: val });
        if (mySeq !== reqSeq) return;
        renderStrongsSearch(data);
      } else {
        const data = await apiGet("/search/api/strongs/verse", { reference: val });
        if (mySeq !== reqSeq) return;
        renderStrongsVerse(data);
      }
    } catch (err) {
      if (mySeq !== reqSeq) return;
      handleApiError(err);
    }
  }

  // --- URL restoration & navigation ---

  function applyURL(searchStr) {
    // Cancel any in-flight request from a previous tab or query.
    ++reqSeq;
    lastSearchData = null;

    const sp = new URLSearchParams(searchStr || "");
    const tab = sp.get("tab") || "search";
    setActiveTab(tab);
    clearError();
    clearNode(resultsEl);
    setStatus("");

    activeRecord = null;
    activeRelatedTarget = null;
    rCleanWrap.classList.add("hidden");

    if (activeTab === "search") {
      sQuery.value = sp.get("q") || "";
      setSearchMode(sp.get("mode") || "hybrid");
      setSelectValue(sSource, sp.get("sources") || "");
      setSelectValue(sVolume, sp.get("volume") || "");
      populateBooks(sVolume.value);
      setSelectValue(sBook, sp.get("book") || "");
      sSpeaker.value = sp.get("speaker") || "";
      sFromYear.value = sp.get("from_year") || "";
      sToYear.value = sp.get("to_year") || "";
      setSelectValue(sCollection, sp.get("collection") || "");
      setSelectValue(sLimit, sp.get("limit") || "20");
      if (sShowScores) sShowScores.checked = sp.get("scores") === "1";
      updateFilterBadge();
      if (countActiveFilters() > 0) setFiltersOpen(true);
      if (sQuery.value.trim()) {
        runSearch(false);
      } else {
        renderStarter("search");
      }
      return;
    }

    if (activeTab === "reference") {
      const typ = sp.get("type");
      const id = sp.get("id");
      if (typ && id) {
        activeRecord = { type: typ, id: id };
        rRef.value = "";
        rClean.checked = sp.get("clean") !== "0";
        rCleanWrap.classList.remove("hidden");
        runReference(false);
      } else {
        rRef.value = sp.get("ref") || sp.get("reference") || "";
        rXrefs.checked = sp.get("cross_refs") === "1" || sp.get("cross_refs") === "true";
        rStrongs.checked = sp.get("strongs") === "1" || sp.get("strongs") === "true";
        if (rRef.value.trim()) {
          runReference(false);
        } else {
          renderStarter("reference");
        }
      }
      return;
    }

    if (activeTab === "related") {
      const typ = sp.get("type");
      const id = sp.get("id");
      relRef.value = sp.get("ref") || sp.get("reference") || "";
      relHops.value = sp.get("hops") === "2" ? "2" : "1";
      relLimit.value = sp.get("limit") || "30";
      const kParam = sp.get("kinds");
      if (kParam) {
        const set = new Set(kParam.split(",").map((x) => x.trim()));
        for (const cb of relKinds) cb.checked = set.has(cb.value);
      } else {
        for (const cb of relKinds) cb.checked = true;
      }
      if (relRef.value.trim()) {
        runRelated(false);
      } else if (typ && id) {
        activeRelatedTarget = { type: typ, id: id };
        runRelated(false);
      } else {
        renderStarter("related");
      }
      return;
    }

    if (activeTab === "citations") {
      cRef.value = sp.get("ref") || sp.get("reference") || "";
      cLimit.value = sp.get("limit") || "";
      if (cRef.value.trim()) {
        runCitations(false);
      } else {
        renderStarter("citations");
      }
      return;
    }

    if (activeTab === "strongs") {
      setStrongsMode(sp.get("smode") || "define");
      stInput.value = sp.get("q") || sp.get("number") || sp.get("word") || sp.get("ref") || "";
      if (stInput.value.trim()) {
        runStrongs(false);
      } else {
        renderStarter("strongs");
      }
    }
  }

  function navigateTo(href, push) {
    const u = new URL(href, window.location.origin);
    if (push) history.pushState(null, "", u.pathname + u.search);
    applyURL(u.search);
    window.scrollTo({ top: 0, behavior: "auto" });
  }

  // --- Event wiring ---

  for (const btn of tabs) {
    btn.addEventListener("click", function () {
      const target = btn.dataset.tab;
      if (target === activeTab) return;
      ++reqSeq;
      lastSearchData = null;
      setActiveTab(target);
      clearError();
      setStatus("");
      if (target === "search") {
        history.pushState(null, "", "/search");
      } else {
        history.pushState(null, "", appHref({ tab: target }));
      }
      renderStarter(target);
    });
  }

  for (const btn of modeBtns) {
    btn.addEventListener("click", function () {
      setSearchMode(btn.dataset.mode);
    });
  }

  for (const btn of smodeBtns) {
    btn.addEventListener("click", function () {
      setStrongsMode(btn.dataset.smode);
      stInput.focus();
    });
  }

  toggleFiltersBtn.addEventListener("click", function () {
    const open = filterDrawer.classList.contains("collapsed");
    setFiltersOpen(open);
  });

  sVolume.addEventListener("change", function () {
    populateBooks(sVolume.value);
    updateFilterBadge();
  });

  for (const field of [sSource, sBook, sSpeaker, sFromYear, sToYear, sCollection, sLimit]) {
    field.addEventListener("change", updateFilterBadge);
    field.addEventListener("input", updateFilterBadge);
  }

  if (sShowScores) {
    sShowScores.addEventListener("change", function () {
      if (activeTab === "search" && lastSearchData) {
        renderSearchResults(lastSearchData);
      }
    });
  }

  clearFiltersBtn.addEventListener("click", function () {
    sSource.value = "";
    sVolume.value = "";
    populateBooks("");
    sBook.value = "";
    sSpeaker.value = "";
    sFromYear.value = "";
    sToYear.value = "";
    sCollection.value = "";
    sLimit.value = "20";
    if (sShowScores) sShowScores.checked = false;
    updateFilterBadge();
  });

  formSearch.addEventListener("submit", function (ev) {
    ev.preventDefault();
    runSearch(true);
  });

  formReference.addEventListener("submit", function (ev) {
    ev.preventDefault();
    activeRecord = null;
    rCleanWrap.classList.add("hidden");
    runReference(true);
  });

  rClean.addEventListener("change", function () {
    if (activeRecord) runReference(true);
  });

  formRelated.addEventListener("submit", function (ev) {
    ev.preventDefault();
    runRelated(true);
  });

  formCitations.addEventListener("submit", function (ev) {
    ev.preventDefault();
    runCitations(true);
  });

  formStrongs.addEventListener("submit", function (ev) {
    ev.preventDefault();
    runStrongs(true);
  });

  window.addEventListener("popstate", function () {
    applyURL(window.location.search);
  });

  // --- Boot ---

  // Start filters collapsed on narrow phone screens unless a filter is in the URL.
  if (window.innerWidth <= 640) {
    setFiltersOpen(false);
  } else {
    setFiltersOpen(true);
  }

  // Restore URL state immediately so typing is never wiped while filters load.
  applyURL(window.location.search);
  loadFilters();
})();
