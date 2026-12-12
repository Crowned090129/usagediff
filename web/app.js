"use strict";
(() => {
  const $ = (id) => document.getElementById(id);
  const files = { bill: [], logs: [] };
  let last = null;
  let target = "bill";

  // Instantiate the embedded WebAssembly from bytes: no fetch, no network.
  async function boot() {
    const b64 = $("wasm-b64").textContent.trim();
    const bin = Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
    const go = new Go();
    const { instance } = await WebAssembly.instantiate(bin, go.importObject);
    go.run(instance);
    $("status").textContent = "Ready. Nothing has been uploaded.";
    $("sample").disabled = false;
    refresh();
    if (location.hash === "#sample") $("sample").click();
  }

  function refresh() {
    for (const role of ["bill", "logs"]) {
      const ul = $("z-" + role).querySelector("ul");
      ul.replaceChildren(...files[role].map((f, i) => {
        const li = document.createElement("li");
        const s = document.createElement("span");
        s.textContent = `${f.name} (${(f.text.length / 1024).toFixed(0)} KB)`;
        const x = document.createElement("button");
        x.textContent = "remove";
        x.onclick = (e) => { e.stopPropagation(); files[role].splice(i, 1); refresh(); };
        li.append(s, x);
        return li;
      }));
    }
    $("run").disabled = !(window.usagediffReady && files.bill.length && files.logs.length);
  }

  async function add(role, list) {
    for (const f of list) files[role].push({ name: f.name, text: await f.text(), role });
    refresh();
  }

  for (const role of ["bill", "logs"]) {
    const z = $("z-" + role);
    z.onclick = () => { target = role; $("pick").click(); };
    z.onkeydown = (e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); z.click(); } };
    z.ondragover = (e) => { e.preventDefault(); z.classList.add("over"); };
    z.ondragleave = () => z.classList.remove("over");
    z.ondrop = (e) => { e.preventDefault(); z.classList.remove("over"); add(role, e.dataTransfer.files); };
  }
  $("pick").onchange = (e) => { add(target, e.target.files); e.target.value = ""; };

  function run() {
    $("err").textContent = "";
    $("status").textContent = "Checking…";
    setTimeout(() => {
      const t0 = performance.now();
      const r = usagediffCheck([...files.bill, ...files.logs], {});
      $("log").textContent = r.log || "";
      $("logbox").hidden = !r.log;
      if (r.error) {
        $("err").textContent = r.error;
        $("status").textContent = "";
        return;
      }
      last = r;
      const fr = $("report");
      fr.srcdoc = r.html;
      fr.hidden = false;
      $("dl-html").hidden = $("dl-json").hidden = false;
      $("status").textContent = `Done in ${((performance.now() - t0) / 1000).toFixed(1)} s. Nothing was uploaded.`;
    }, 20);
  }
  $("run").onclick = run;
  $("sample").onclick = () => {
    files.bill = []; files.logs = [];
    for (const f of usagediffSample()) files[f.role].push(f);
    refresh();
    run();
  };

  function download(name, text, type) {
    const a = document.createElement("a");
    a.href = URL.createObjectURL(new Blob([text], { type }));
    a.download = name;
    a.click();
    setTimeout(() => URL.revokeObjectURL(a.href), 1000);
  }
  $("dl-html").onclick = () => last && download("ai-bill-report.html", last.html, "text/html");
  $("dl-json").onclick = () => last && download("ai-bill-report.json", last.json, "application/json");

  boot().catch((e) => { $("status").textContent = ""; $("err").textContent = "Could not start the checker: " + e; });
})();
