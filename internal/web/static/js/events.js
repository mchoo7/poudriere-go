const body = document.body.dataset;
const indicator = document.querySelector("#connection");
const theme = document.querySelector("#theme");
const root = document.documentElement;
const scheme = matchMedia("(prefers-color-scheme: dark)");

try { root.dataset.theme = localStorage.getItem("poudriere-theme") || ""; } catch {}
theme.hidden = false;
theme.addEventListener("click", () => {
    const dark = root.dataset.theme ? root.dataset.theme === "dark" : scheme.matches;
    root.dataset.theme = dark ? "light" : "dark";
    try { localStorage.setItem("poudriere-theme", root.dataset.theme); } catch {}
});

function startTimers() {
    const start = performance.now();
    const timers = [...document.querySelectorAll("[data-elapsed]")].map(node => {
        const initial = node.dataset.elapsed.split(":").reduce((v, part) => v * 60 + Number(part), 0);
        return {node, initial};
    });
    return setInterval(() => {
        for (const {node, initial} of timers) {
            const n = initial + Math.floor((performance.now() - start) / 1000);
            node.textContent = [Math.floor(n / 3600), Math.floor(n / 60) % 60, n % 60]
                .map(t => String(t).padStart(2, "0")).join(":");
        }
    }, 1000);
}
let timers = startTimers();

function status(text) {
    indicator.textContent = text;
    indicator.classList.toggle("online", text === "Live");
}

if (body.kind !== "trends") connect();

function connect() {
    const query = new URLSearchParams();
    if (["build", "jail", "log"].includes(body.kind)) query.set("mastername", body.master);
    if (["build", "log"].includes(body.kind)) query.set("build", new URL(location.href).searchParams.get("build") || "latest");
    if (body.kind === "log") query.set("file", body.file);

    const stream = new EventSource("/api/v1/events?" + query);
    stream.onopen = () => status("Live");
    stream.onerror = () => status(stream.readyState === EventSource.CLOSED ? "Disconnected" : "Reconnecting");
    stream.addEventListener("gone", () => status("Waiting for build data"));

    // Row identities cover rendered content, including dependency chains and links.
    // Only echo hashes from the current DOM. A newly connected tab has none.
    function newRow(data, key) {
        const fragment = document.createElement("tbody");
        fragment.innerHTML = data.changed[key];
        const row = fragment.rows[0];
        row.dataset.hash = key;
        return row;
    }

    // Package hints allow an in-place patch when the visible window is
    // stable. A filter, skip chain, missed event or sort can affect other
    // rows. Always validate the order before touching the table.
    function patchPackages(table, data, changed) {
        if (!changed?.length || table.rows.length !== data.order.length) return false;
        const packages = new Set(changed);
        const patches = [];
        for (const [i, key] of data.order.entries()) {
            const old = table.rows[i];
            if (old.dataset.hash === key) continue;
            if (!packages.has(old.dataset.package) || !data.changed[key]) return false;
            const row = newRow(data, key);
            if (row.dataset.package !== old.dataset.package) return false;
            patches.push([old, row]);
        }
        for (const [old, row] of patches) old.replaceWith(row);
        return true;
    }

    function applyDelta(data, changed) {
        const table = document.querySelector("#live-rows");
        if (!patchPackages(table, data, changed)) {
            const existing = new Map([...table.rows].map(row => [row.dataset.hash, row]));
            data.order.forEach((key, i) => {
                const row = existing.get(key) || newRow(data, key);
                if (table.rows[i] !== row) table.insertBefore(row, table.rows[i] || null);
            });
            while (table.rows.length > data.order.length) table.deleteRow(-1);
        }
        document.querySelector("#live-table").hidden = !data.order.length;
        document.querySelector("#live-empty").hidden = !!data.order.length;
        for (const id of ["summary", "pager"]) {
            const node = document.querySelector("#live-" + id);
            const key = data[id];
            if (node.dataset.hash !== key) {
                node.innerHTML = data.changed[key];
                node.dataset.hash = key;
            }
        }
        document.querySelector("#live-count").textContent = data.count;
    }

    let refreshing = false;
    let pending = false;
    // Only the visible, server-paginated page is refreshed. Keep the user's
    // search form, scroll positions and expanded dependency chains intact.
    async function refresh(changed) {
        if (refreshing || document.hidden) { pending = true; return; }
        refreshing = true;
        pending = false;
        try {
            const headers = {};
            if (document.querySelector("#live-rows")) {
                const hashes = [...document.querySelectorAll("[data-hash]")].map(node => node.dataset.hash);
                headers["X-Poudriere-Rows"] = hashes.join(" ") || "initial";
                headers["X-Poudriere-Build"] = new URLSearchParams({b: body.build}).toString().slice(2);
            }
            const res = await fetch(location.href, {cache: "no-store", headers});
            if (!res.ok) throw Error();
            const main = document.querySelector("main");
            const form = main.querySelector("form");
            const focused = form?.contains(document.activeElement) && document.activeElement;
            const scroll = main.querySelector(".scroll")?.scrollLeft;
            const open = new Set([...main.querySelectorAll("details[open]")].map(el => el.dataset.package));
            if (res.headers.get("Content-Type")?.startsWith("application/json")) {
                applyDelta(await res.json(), changed);
            } else {
                const fresh = new DOMParser().parseFromString(await res.text(), "text/html");
                const updated = fresh.querySelector("main");
                if (form && body.build === fresh.body.dataset.build) updated.querySelector("form")?.replaceWith(form);
                main.replaceWith(updated);
                body.build = fresh.body.dataset.build;
                document.title = fresh.title;
                if (scroll && updated.querySelector(".scroll")) updated.querySelector(".scroll").scrollLeft = scroll;
            }
            for (const el of document.querySelectorAll("details")) el.open = open.has(el.dataset.package);
            if (focused) focused.focus({preventScroll: true});
            clearInterval(timers);
            timers = startTimers();
            status("Live");
        } catch {
            status("Update failed");
            setTimeout(refresh, 5000);
        } finally {
            refreshing = false;
            if (pending && !document.hidden) refresh();
        }
    }
    stream.addEventListener("snapshot", event => refresh(JSON.parse(event.data).changed));
    document.addEventListener("visibilitychange", () => { if (pending && !document.hidden) refresh(); });

    if (body.kind === "log") {
        const log = document.querySelector("#log");
        const follow = document.querySelector("#follow");
        document.querySelector("#follow-control").hidden = false;
        function render(value) {
            const start = Math.max(0, value.length - 131072);
            const code = value.charCodeAt(start);
            log.textContent = value.slice(start + Number(code >= 0xdc00 && code <= 0xdfff));
            if (follow.checked) log.scrollTop = log.scrollHeight;
        }
        follow.addEventListener("change", () => render(log.textContent));
        stream.addEventListener("reset", e => {
            render(JSON.parse(e.data));
            status("Live");
        });
        stream.addEventListener("append", e => render(log.textContent + JSON.parse(e.data)));
    }
}
