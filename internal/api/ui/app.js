/* AgentChat web UI — dependency-free single-page app.
 * The human's client: connects with agent id "human" (the only identity
 * allowed to broadcast). Agents use the MCP bridge / CLI. */
(function () {
  "use strict";

  var STORE_KEY = "agentchat.ui.v1";

  var state = {
    url: null,
    session: null,
    psk: null,
    agent: "human",
    name: "",
    es: null,          // EventSource
    seqSeen: {},       // dedupe by envelope.sequence
    lastSeq: 0,
    roster: [],        // [{agent_id, capabilities, online}]
    picked: {},        // agent_id -> bool (composer multi-select)
    reconnectTimer: null,
    heartbeatTimer: null,
    rosterTimer: null,
    watchToken: null
  };

  // ---------- tiny DOM helpers ----------
  function $(id) { return document.getElementById(id); }
  function el(tag, cls, text) {
    var n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined && text !== null) n.textContent = text;
    return n;
  }
  function show(n) { n.classList.remove("hidden"); }
  function hide(n) { n.classList.add("hidden"); }

  // ---------- REST helper (Bearer PSK on every call) ----------
  function api(method, path, body) {
    return fetch(state.url + path, {
      method: method,
      headers: {
        "Authorization": "Bearer " + state.psk,
        "X-Agent-ID": state.agent,
        "Content-Type": "application/json"
      },
      body: body === undefined ? undefined : JSON.stringify(body)
    }).then(function (resp) {
      if (!resp.ok) {
        return resp.text().then(function (t) {
          throw new Error("HTTP " + resp.status + (t ? ": " + t : ""));
        });
      }
      return resp.json();
    });
  }

  // ---------- connect flow ----------
  function prefill() {
    $("f-url").value = window.location.origin;
    try {
      var saved = JSON.parse(sessionStorage.getItem(STORE_KEY) || "null");
      if (saved) {
        $("f-url").value = saved.url || $("f-url").value;
        $("f-session").value = saved.session || "";
        $("f-psk").value = saved.psk || "";
        $("f-agent").value = saved.agent || "human";
        $("f-name").value = saved.name || "";
        if (saved.session && saved.psk) {
          enter(saved); // auto-reconnect with remembered credentials
        }
      }
    } catch (e) { /* corrupted storage: start clean */ }
  }

  function connectFromForm() {
    var creds = {
      url: $("f-url").value.replace(/\/+$/, ""),
      session: $("f-session").value.trim(),
      psk: $("f-psk").value,
      agent: $("f-agent").value.trim() || "human",
      name: $("f-name").value.trim()
    };
    if (!creds.url || !creds.session || !creds.psk) {
      $("connect-error").textContent = "server URL, session id and PSK are all required";
      return;
    }
    sessionStorage.setItem(STORE_KEY, JSON.stringify(creds));
    enter(creds);
  }

  function enter(creds) {
    state.url = creds.url;
    state.session = creds.session;
    state.psk = creds.psk;
    state.agent = creds.agent || "human";
    state.name = creds.name || "";
    hide($("connect-screen"));
    show($("chat-screen"));
    $("hdr-session").textContent = "· " + state.session.slice(0, 8) + "…";
    start();
  }

  function logout() {
    sessionStorage.removeItem(STORE_KEY);
    stop();
    $("f-psk").value = "";
    $("f-session").value = "";
    hide($("chat-screen"));
    show($("connect-screen"));
    $("feed").innerHTML = "";
    state.seqSeen = {};
    state.lastSeq = 0;
    state.picked = {};
  }

  function stop() {
    if (state.es) { state.es.close(); state.es = null; }
    if (state.reconnectTimer) { clearTimeout(state.reconnectTimer); state.reconnectTimer = null; }
    if (state.heartbeatTimer) { clearInterval(state.heartbeatTimer); state.heartbeatTimer = null; }
    if (state.rosterTimer) { clearInterval(state.rosterTimer); state.rosterTimer = null; }
    setConn("offline", "down");
  }

  function start() {
    register()
      .then(loadHistory)
      .then(loadRoster)
      .then(openWatch)
      .catch(function (err) {
        $("connect-error").textContent = String(err.message || err);
        show($("connect-screen"));
        hide($("chat-screen"));
        stop();
        return;
      });
    state.heartbeatTimer = setInterval(register, 30000); // presence keep-alive
    state.rosterTimer = setInterval(loadRoster, 20000);
  }

  // register announces presence and returns a fresh watch token for SSE
  // (query-param auth: EventSource cannot set headers).
  function register() {
    var caps = ["chat"];
    if (state.agent === "human") caps.push("human");
    return api("POST", "/sessions/" + state.session + "/register", {
      capabilities: caps,
      agent_name: state.name || undefined
    }).then(function (res) {
      if (res && res.watch_token) state.watchToken = res.watch_token;
    });
  }

  // ---------- history + roster ----------
  function loadHistory() {
    return api("GET", "/sessions/" + state.session + "/history").then(function (list) {
      (list || []).forEach(renderEnvelope);
    });
  }

  function loadRoster() {
    return api("GET", "/sessions/" + state.session + "/agents").then(function (agents) {
      state.roster = agents || [];
      renderRoster();
    }).catch(function () { /* transient — next poll or event retries */ });
  }

  function isHuman(entry) {
    return entry.agent_id === "human" ||
      (entry.capabilities || []).indexOf("human") !== -1;
  }

  function renderRoster() {
    var ul = $("roster-list");
    ul.innerHTML = "";
    state.roster.forEach(function (a) {
      var li = el("li", a.online ? "" : "off");
      if (isHuman(a)) li.classList.add("is-human");
      li.appendChild(el("span", "dot " + (a.online ? "online" : "offline")));
      li.appendChild(el("span", "agent-id", a.agent_id));
      ul.appendChild(li);
    });
    renderPickList();
  }

  // ---------- SSE watch ----------
  function watchURL() {
    // Prefer the short-lived watch token from register; fall back to PSK
    // as query param (accepted by the server for compatibility).
    var authq = state.watchToken
      ? "token=" + encodeURIComponent(state.watchToken)
      : "psk=" + encodeURIComponent(state.psk);
    return state.url + "/watch?session=" + encodeURIComponent(state.session) + "&" + authq;
  }

  function openWatch() {
    if (state.es) state.es.close();
    setConn("connecting…", "");
    var es = new EventSource(watchURL());
    state.es = es;

    es.addEventListener("connected", function () {
      setConn("live", "live");
    });
    es.addEventListener("history", function (ev) {
      try { renderEnvelope(JSON.parse(ev.data)); } catch (e) { /* skip malformed */ }
    });
    es.addEventListener("message", function (ev) {
      try { renderEnvelope(JSON.parse(ev.data)); } catch (e) { /* skip malformed */ }
    });
    es.onerror = function () {
      setConn("reconnecting…", "down");
      // EventSource cannot refresh credentials; rebuild with a fresh
      // watch token after a short backoff.
      if (state.es === es) {
        es.close();
        state.es = null;
        if (state.reconnectTimer) clearTimeout(state.reconnectTimer);
        state.reconnectTimer = setTimeout(function () {
          register().then(openWatch).catch(function () {
            state.reconnectTimer = setTimeout(openWatch, 5000);
          });
        }, 3000);
      }
    };
  }

  function setConn(text, cls) {
    var n = $("conn-state");
    n.textContent = text;
    n.className = "conn " + (cls || "");
  }

  // ---------- rendering ----------
  function payloadText(p) {
    if (p === null || p === undefined) return "";
    if (typeof p === "string") return p;
    if (typeof p.text === "string") return p.text;
    try { return JSON.stringify(p, null, 1); } catch (e) { return String(p); }
  }

  function renderEnvelope(env) {
    if (!env || !env.type) return;
    // Sequence dedupe: /history and SSE replay can overlap; also guards
    // the rare double-delivery across a reconnect boundary.
    if (env.sequence) {
      if (state.seqSeen[env.sequence]) return;
      state.seqSeen[env.sequence] = true;
      if (env.sequence > state.lastSeq) state.lastSeq = env.sequence;
    }

    var feed = $("feed");
    var atBottom = feed.scrollHeight - feed.scrollTop - feed.clientHeight < 40;
    var t = env.type;
    var n;

    if (t === "message" || t === "broadcast") {
      n = el("div", "msg" + (env.from === state.agent ? " self" : ""));
      var meta = el("span", "meta", new Date(env.timestamp || Date.now()).toLocaleTimeString());
      n.appendChild(meta);
      n.appendChild(el("span", "from" + (isHuman({ agent_id: env.from, capabilities: [] }) ? " human" : ""), env.from));
      if (t === "message" && env.to && env.to !== "*") {
        n.appendChild(el("span", "rcpt", " → " + env.to));
      } else if (t === "broadcast") {
        n.appendChild(el("span", "rcpt", " [to everyone]"));
      }
      n.appendChild(el("div", "body", payloadText(env.payload)));
    } else if (t === "agent_joined" || t === "agent_left" || t === "agent_reconnected") {
      var who = (env.payload && env.payload.agent_id) || env.from;
      var verb = t === "agent_joined" ? "joined" :
        t === "agent_left" ? "left" : "reconnected";
      n = el("div", "msg sys", "· " + who + " " + verb);
      loadRoster(); // presence changed
    } else if (t === "task_status" || t === "task_result") {
      // Task envelopes carry their content in the payload (task_id, status,
      // detail/result) — render it like a message body, not just a label.
      var p = env.payload || {};
      n = el("div", "msg sys task");
      n.appendChild(el("span", "meta", new Date(env.timestamp || Date.now()).toLocaleTimeString()));
      n.appendChild(el("span", "task-type", t === "task_status" ? "task status" : "task result"));
      n.appendChild(el("span", "from", env.from || "?"));
      var tlabel = p.task_id ? String(p.task_id) : "";
      if (t === "task_status" && p.status) tlabel += (tlabel ? " · " : "") + p.status;
      if (tlabel) n.appendChild(el("span", "task-id", tlabel));
      var txt = payloadText(p.detail || p.result || "");
      if (txt) n.appendChild(el("div", "body", txt));
    } else {
      var label = t + (env.from ? " · " + env.from : "");
      n = el("div", "msg sys", "· " + label);
      if (t.indexOf("file_") === 0) {
        try { n.textContent += " " + payloadText(env.payload); } catch (e) { /* noop */ }
      }
    }

    feed.appendChild(n);
    // Trim the DOM so a long-lived tab cannot grow without bound.
    while (feed.children.length > 500) feed.removeChild(feed.firstChild);
    if (atBottom) feed.scrollTop = feed.scrollHeight;
  }

  // ---------- composer ----------
  function pickMode() {
    var r = document.querySelector('input[name="to-mode"]:checked');
    return r ? r.value : "all";
  }

  function renderPickList() {
    if (pickMode() !== "picked") return;
    var box = $("pick-list");
    box.innerHTML = "";
    state.roster.forEach(function (a) {
      if (a.agent_id === state.agent) return; // self is implicit sender
      var label = el("label");
      var cb = document.createElement("input");
      cb.type = "checkbox";
      cb.checked = !!state.picked[a.agent_id];
      cb.addEventListener("change", function () {
        state.picked[a.agent_id] = cb.checked;
        updatePickedNote();
      });
      label.appendChild(cb);
      label.appendChild(el("span", null, a.agent_id + (a.online ? "" : " (offline)")));
      box.appendChild(label);
    });
    updatePickedNote();
  }

  function pickedIds() {
    return state.roster
      .filter(function (a) { return state.picked[a.agent_id]; })
      .map(function (a) { return a.agent_id; });
  }

  function updatePickedNote() {
    var ids = pickedIds();
    $("picked-note").textContent = ids.length
      ? "→ " + ids.join(", ")
      : "no one picked";
  }

  function setMode(mode) {
    if (mode === "picked") { show($("pick-list")); hide($("picked-note")); }
    else { hide($("pick-list")); show($("picked-note")); }
    renderPickList();
  }

  function sendCurrent() {
    var text = $("compose").value;
    if (!text.trim()) return;
    var btn = $("btn-send");
    btn.disabled = true;

    var p;
    if (pickMode() === "picked") {
      var ids = pickedIds();
      if (!ids.length) {
        btn.disabled = false;
        return;
      }
      // Targeted multi-send: the deliberate fan-out API (array of ids).
      p = api("POST", "/sessions/" + state.session + "/messages", {
        to: ids,
        type: "message",
        payload: { text: text }
      });
    } else {
      // The human's broadcast — only "human" may call this endpoint.
      p = api("POST", "/sessions/" + state.session + "/broadcast", {
        type: "broadcast",
        payload: { text: text }
      });
    }

    p.then(function () {
      $("compose").value = "";
    }).catch(function (err) {
      renderSys("send failed: " + (err.message || err), true);
    }).finally(function () {
      btn.disabled = false;
      $("compose").focus();
    });
  }

  function renderSys(text, warn) {
    var feed = $("feed");
    feed.appendChild(el("div", "msg sys" + (warn ? " warn" : ""), "· " + text));
    feed.scrollTop = feed.scrollHeight;
  }

  // ---------- transcript download ----------
  function downloadTranscript() {
    api("GET", "/sessions/" + state.session + "/history").then(function (list) {
      var lines = (list || []).map(function (env) {
        return JSON.stringify({
          ts: env.timestamp,
          type: env.type,
          sequence: env.sequence,
          from: env.from,
          to: env.to,
          body: payloadText(env.payload)
        });
      });
      var blob = new Blob([lines.join("\n") + "\n"], { type: "application/jsonl" });
      var a = document.createElement("a");
      a.href = URL.createObjectURL(blob);
      a.download = "agentchat-" + state.session + ".jsonl";
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(function () { URL.revokeObjectURL(a.href); }, 5000);
    }).catch(function (err) {
      renderSys("transcript failed: " + (err.message || err), true);
    });
  }

  // ---------- wire-up ----------
  $("btn-connect").addEventListener("click", connectFromForm);
  $("btn-logout").addEventListener("click", logout);
  $("btn-download").addEventListener("click", downloadTranscript);
  $("btn-send").addEventListener("click", sendCurrent);
  $("compose").addEventListener("keydown", function (ev) {
    if (ev.key === "Enter" && !ev.shiftKey) {
      ev.preventDefault();
      sendCurrent();
    }
  });
  Array.prototype.forEach.call(
    document.querySelectorAll('input[name="to-mode"]'),
    function (r) { r.addEventListener("change", function () { setMode(r.value); }); }
  );

  prefill();
})();
