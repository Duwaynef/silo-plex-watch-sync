const csrfToken = document.documentElement.dataset.csrfToken ?? "";
const $ = (selector: string): any => document.querySelector(selector);
const $$ = (selector: string): NodeListOf<HTMLElement> => document.querySelectorAll(selector);
const route = location.pathname.slice(0, location.pathname.lastIndexOf("/admin/plex-sync")) + "/admin/plex-sync";
let siloUsers: Row[] = [],
  plexUsers: Row[] = [],
  savedMappings: OutgoingMapping[] = [];
const tabs = ["overview", "connection", "mappings", "live", "activity"];
const focusTargets: Record<string, string> = {
  "connection/silo": "#silo-access-title",
  "live/inbound": "#panel-inbound h2",
  "live/outbound": "#outbound-title",
};

function setTab(target: string, push = true, focus = push): void {
  const [path, query] = target.split("?", 2);
  const [requested] = path.split("/");
  const tab = tabs.includes(requested) ? requested : "overview";
  for (const link of $$("[data-tab]")) {
    if (link.dataset.tab === tab) link.setAttribute("aria-current", "page");
    else link.removeAttribute("aria-current");
  }
  for (const name of tabs) {
    $("#panel-" + name).hidden = name !== tab;
  }
  const hash = "#" + (requested === tab ? target : tab);
  if (push && location.hash !== hash) history.pushState(null, "", hash);
  if (tab === "activity") {
    const params = new URLSearchParams(query);
    if (query) {
      for (const name of ["search", "type", "result", "direction"])
        $("#activity-" + name).value = params.get(name) || "";
      activityProfile = params.get("profile") || "";
      activityAccount = params.get("account") || "";
      activityLimit = 25;
    }
    if (settingsLoaded) renderActivity();
  }
  if (focus) {
    const heading = $(focusTargets[path] || "#panel-" + tab + " h2");
    heading.tabIndex = -1;
    heading.focus({ preventScroll: true });
    if (focusTargets[path]) heading.scrollIntoView({ block: "start" });
    else window.scrollTo(0, 0);
  }
  document.dispatchEvent(new Event("plex-sync-tab-change"));
}
document.addEventListener("click", (event) => {
  const link = event.target instanceof Element ? event.target.closest<HTMLAnchorElement>('a[href^="#"]') : null;
  if (
    !link ||
    link.hash === "#content" ||
    event.defaultPrevented ||
    event.metaKey ||
    event.ctrlKey ||
    event.shiftKey ||
    event.altKey
  )
    return;
  event.preventDefault();
  setTab(link.hash.slice(1));
});
window.addEventListener("hashchange", () => {
  if (location.hash !== "#content") setTab(location.hash.slice(1), false);
});
window.addEventListener("popstate", () => {
  if (location.hash !== "#content") setTab(location.hash.slice(1), false);
});
function option(value: string, label: string) {
  const o = document.createElement("option");
  o.value = value;
  o.textContent = label;
  return o;
}
async function fetchSiloAPI(path: string, query: Record<string, string> = {}) {
  const response = await fetch(route + "/silo-api", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ csrf_token: csrfToken, path, query }),
  });
  const data = await response.json();
  if (!response.ok)
    throw new Error(data.detail || data.message || data.error || "Silo API error HTTP " + response.status);
  return data;
}
async function readSiloCollection(path: string, paginated = false) {
  const rows = [];
  let cursor = "";
  do {
    const url = new URL("/api/v2" + path, location.origin);
    if (paginated) {
      url.searchParams.set("limit", "200");
      if (cursor) url.searchParams.set("cursor", cursor);
    }
    const data = await fetchSiloAPI(path, Object.fromEntries(url.searchParams));
    if (Array.isArray(data)) return data;
    if (!Array.isArray(data.items)) throw new Error(path + ": unexpected response from the Silo API.");
    rows.push(...data.items);
    cursor = paginated ? data.page?.next_cursor || "" : "";
    if (paginated && data.page?.has_more && !cursor)
      throw new Error(path + ": the Silo API reported another page without a cursor.");
    if (rows.length > 10000) throw new Error(path + ": the list exceeds the 10,000-entry safety limit.");
  } while (cursor);
  return rows;
}
let siloAPIKeySet = false;
let settingsLoaded = false;
let activityProfile = "";
let activityAccount = "";
let siloDirectoryStatus: "unchecked" | "verified" | "failed" = "unchecked";

function siloAccessLabel(): string {
  if (!siloAPIKeySet) return "Silo API key missing.";
  if (siloDirectoryStatus === "verified") return "Silo profile access verified.";
  if (siloDirectoryStatus === "failed") return "Silo profile access could not be verified.";
  return "Silo API key saved. Verify profile access.";
}

async function loadSiloUsersWithAPIKey(): Promise<void> {
  $("#mapping-help").textContent = "Loading Silo accounts and profiles…";
  try {
    const accounts = await readSiloCollection("/admin/users", true);
    const directory: Row[] = [];
    for (const account of accounts) {
      const userID = String(account.id ?? account.user_id ?? "");
      if (!userID) continue;
      const profiles = await readSiloCollection("/admin/users/" + encodeURIComponent(userID) + "/profiles");
      for (const profile of profiles) {
        const profileID = String(profile.id ?? profile.profile_id ?? "");
        if (!profileID) continue;
        directory.push({
          user_id: userID,
          username: account.username || account.name || "",
          profile_id: profileID,
          profile_name: profile.name || profile.profile_name || profile.display_name || "",
        });
      }
    }
    siloUsers = directory;
    siloDirectoryStatus = "verified";
    $("#mapping-help").textContent = directory.length
      ? "Choose only the profiles you want to sync."
      : "Silo returned no profiles.";
    await refreshMappingDirectories();
  } catch (error) {
    siloDirectoryStatus = "failed";
    $("#mapping-help").textContent =
      "Could not read all Silo profiles. Check the API address and key permissions in Configuration.";
    renderOverview();
    throw error;
  } finally {
    setNotice("#connection-silo-status", siloAccessLabel(), siloDirectoryStatus === "failed");
  }
}
async function loadSiloUsers() {
  const response = await fetch(route + "/profiles", { cache: "no-store" });
  if (!response.ok) throw new Error("The list of profiles observed by the plugin is unavailable.");
  const profiles = await response.json();
  siloUsers = Array.isArray(profiles) ? profiles : [];
  $("#mapping-help").textContent = siloUsers.length
    ? "Showing profiles already seen by Plex Watch Sync. Add the Silo admin API key in plugin Configuration to load every Silo profile."
    : "No profiles are available yet. Add the Silo admin API key in plugin Configuration, or play and stop an item in Silo to make a profile available.";
}
async function saveOptions() {
  await requestPlugin("/config", {
    revision: liveRevision,
    export_enabled: $("#export-enabled").checked,
    dry_run: $("#dry-run").checked,
    use_first_plex_match: $("#first-plex-match").checked,
  });
  liveDirty = false;
  await load();
  setNotice("#status", "Live sync settings saved.");
}

async function load() {
  const config = await requestPlugin("/config");
  applyConfig(config);
  try {
    plexUsers = config.configured ? await requestPlugin("/plex-accounts") : [];
  } catch {
    setNotice("#incoming-status", "Plex accounts are unavailable. Test the connection and try again.", true);
  }
  if (siloAPIKeySet) {
    try {
      await loadSiloUsersWithAPIKey();
      await loadIncoming().catch((error) => setNotice("#inbound-status", error.message, true));
      return;
    } catch {
      // Existing mappings can still use the profiles observed by the plugin.
    }
  }
  if (!siloAPIKeySet || !siloUsers.length) {
    try {
      await loadSiloUsers();
    } catch {
      $("#mapping-help").textContent = "Silo profiles are unavailable.";
    }
  }
  await refreshMappingDirectories();
  await loadIncoming().catch((error) => setNotice("#inbound-status", error.message, true));
}

function applySiloThemeColor(): void {
  const color = document.querySelector<HTMLMetaElement>('meta[name="theme-color"]');
  if (!color) return;
  const background = getComputedStyle(document.documentElement).getPropertyValue("--background").trim();
  if (background) color.content = background;
}

function applySiloReadability(): void {
  const read = (key: string): string | null => {
    try {
      return localStorage.getItem(key);
    } catch {
      return null;
    }
  };
  const owner = read("silo-ui-cache-owner") ?? "device";
  const root = document.documentElement;
  const scale = read(`silo-ui-text-scale:${owner}`);
  const contrast = read(`silo-ui-high-contrast:${owner}`);
  root.dataset.textScale = scale === "large" || scale === "x-large" ? scale : "default";
  root.dataset.textWeight = read(`silo-ui-text-weight:${owner}`) === "strong" ? "strong" : "default";
  root.dataset.highContrast = String(
    contrast === "true" || (contrast !== "false" && matchMedia("(prefers-contrast: more)").matches),
  );
}

applySiloReadability();
applySiloThemeColor();

type Row = Record<string, any>;
let config: Row = {};
let liveDirty = false;
let mappingRevision = 0;
let liveRevision = 0;
let activityLimit = 25;
let authFlow = 0;
const dateTime = new Intl.DateTimeFormat("en", {
  year: "numeric",
  month: "short",
  day: "numeric",
  hour: "numeric",
  minute: "2-digit",
  timeZoneName: "short",
});
const statuses: Record<string, string> = {
  ready: "Ready",
  already_present: "Already present",
  skipped: "Skipped",
  pending: "Pending",
  missing_in_plex: "Dated play missing",
  imported: "Imported",
  accepted: "Accepted by Plex",
  marked_watched: "Mark as watched accepted",
  failed: "Failed",
  needs_verification: "Needs verification",
};

const pluginRequestError = "The plugin could not complete the request. Try again.";

async function requestPlugin<Result = Row>(path: string, payload?: Row): Promise<Result> {
  const response = await fetch(
    route + path,
    payload
      ? {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ ...payload, csrf_token: csrfToken }),
        }
      : { cache: "no-store" },
  );
  const result = await response.json().catch(() => null);
  if (!response.ok || !result) {
    throw Object.assign(new Error(typeof result?.error === "string" ? result.error : pluginRequestError), {
      status: response.status,
    });
  }
  return result;
}

function setNotice(selector: string, message: string, error = false): void {
  const node = $(selector);
  node.textContent = message;
  node.classList.toggle("error", error);
}

function report(selector: string, action: () => Promise<void>): void {
  const button = document.activeElement;
  if (button instanceof HTMLButtonElement && button.getAttribute("aria-busy") === "true") return;
  if (button instanceof HTMLButtonElement) button.setAttribute("aria-busy", "true");
  action()
    .catch((error) => {
      const draftConflict =
        error.status === 409 && ["#incoming-status", "#inbound-status", "#status"].includes(selector);
      setNotice(
        selector,
        draftConflict
          ? error.message + " Your draft is kept. Review the saved settings before retrying."
          : error.message,
        true,
      );
      if (draftConflict) showConflictRecovery(selector);
    })
    .finally(() => {
      if (button instanceof HTMLButtonElement) button.removeAttribute("aria-busy");
    });
}

function profileKey(row: Row): string {
  return JSON.stringify([String(row.user_id), String(row.profile_id)]);
}

function destinations(entry: Row): { source: string; target: string } {
  const profile = siloUsers.find((user) => profileKey(user) === profileKey(entry)) ?? entry;
  const mapping = savedMappings.find((row) => profileKey(row) === profileKey(entry));
  const account =
    mapping &&
    plexUsers.find(
      (row) => row.account_id === mapping.plex_account_id || row.account_ids?.includes(mapping.plex_account_id),
    );
  return {
    source:
      (profile.username || "Silo account " + profile.user_id) +
      " / " +
      (profile.profile_name || "Profile " + profile.profile_id),
    target: account?.username || (mapping ? "Plex account " + mapping.plex_account_id : "Unmapped"),
  };
}

function applyConfig(next: Row): void {
  const changed = config.revision !== undefined && next.revision !== config.revision;
  if (siloAPIKeySet !== Boolean(next.silo_api_key_set) || config.silo_api_origin !== next.silo_api_origin) {
    siloDirectoryStatus = "unchecked";
  }
  config = next;
  settingsLoaded = true;
  savedMappings = next.mappings || [];
  siloAPIKeySet = Boolean(next.silo_api_key_set);
  const mode = next.mapping_review
    ? "Review mappings"
    : !next.configured || !next.export_enabled
      ? "Live sync off"
      : next.dry_run
        ? "Preview mode"
        : "Live sync on";
  if (!liveDirty) {
    $("#export-enabled").checked = next.export_enabled;
    $("#dry-run").checked = next.dry_run;
    $("#first-plex-match").checked = Boolean(next.use_first_plex_match);
    liveRevision = next.revision;
  }
  const modeTone = mode === "Live sync on" ? "success" : mode === "Live sync off" ? "" : "warning";
  setBadge("#live-mode", mode, modeTone);
  setBadge("#outbound-mode", mode, modeTone);
  const checked = Boolean(!next.connection_error && next.connection_checked_at);
  setNotice("#connection-silo-status", siloAccessLabel(), siloDirectoryStatus === "failed");
  $("#verify-silo").disabled = !siloAPIKeySet;
  $("#check-webhooks").disabled = !next.configured;
  $("#live-status").textContent = next.last_event_at
    ? "Last playback event received " + dateTime.format(new Date(next.last_event_at)) + "."
    : "No playback event has been recorded. Play and stop an item in a mapped Silo profile to check delivery.";
  $("#last-live-error").textContent = next.last_skip_reason ? "Last playback issue: " + next.last_skip_reason : "";
  $("#last-write").textContent = next.last_write_at
    ? "Last confirmed live write " + dateTime.format(new Date(next.last_write_at)) + "."
    : "No confirmed live write recorded.";
  for (const selector of ["#export-enabled", "#dry-run", "#first-plex-match", "#save-options"])
    $(selector).disabled = !next.configured || next.mapping_review || !savedMappings.length;
  updateIncomingDraft();
  for (const selector of ["#test-connection", "#disconnect-plex", "#change-server"])
    $(selector).hidden = !next.configured;
  $("#connect-plex").textContent = next.configured ? "Reconnect Plex" : "Connect Plex";
  $("#step-authorize").className = next.configured ? "step done" : "step active";
  $("#step-server").className = next.configured ? "step done" : "step";
  $("#step-ready").className = checked ? "step done" : next.configured ? "step active" : "step";
  $("#step-authorize").textContent = next.configured ? "1 · Account authorized" : "1 · Authorize account";
  $("#step-server").textContent = next.configured ? "2 · Server selected" : "2 · Select server";
  $("#step-ready").textContent = checked ? "3 · Connection verified" : "3 · Test connection";
  $("#plex-server-label").textContent = next.server_name ? "Selected Plex server" : "Choose a Plex server";
  $("#plex-server-description").textContent = next.server_name
    ? next.server_name + (checked ? " · Connection verified" : " · Not yet verified")
    : "The server that receives mapped playback updates.";
  setNotice(
    "#connection-status",
    next.configured
      ? !next.server_id
        ? "Reconnect Plex to verify this older connection’s server identity."
        : "Saved server: " + (next.server_name || "Plex")
      : "Connect a Plex server to continue.",
  );
  updateLiveDraft();
  renderActivity();
  renderOverview();
}

function resetAuth(): void {
  authFlow++;
  for (const selector of ["#open-plex", "#cancel-plex", "#server-picker"]) $(selector).hidden = true;
  $("#connect-plex").disabled = false;
  $("#change-server").disabled = false;
}

async function connectPlex(): Promise<void> {
  resetAuth();
  const attempt = authFlow;
  $("#connect-plex").disabled = true;
  $("#change-server").disabled = true;
  $("#cancel-plex").hidden = false;
  setNotice("#connection-status", "Preparing Plex sign-in…");
  try {
    const flow = await requestPlugin("/auth/start", {});
    if (attempt !== authFlow) return;
    $("#open-plex").href = flow.auth_url;
    $("#open-plex").hidden = false;
    $("#step-authorize").className = "step active";
    $("#step-server").className = "step";
    $("#step-ready").className = "step";
    setNotice(
      "#connection-status",
      "Waiting for Plex approval. Open Plex and approve access before " +
        dateTime.format(new Date(flow.expires_at)) +
        ".",
    );
    $("#open-plex").focus();
    while (attempt === authFlow) {
      const result = await requestPlugin("/auth/poll", { flow_id: flow.flow_id });
      if (attempt !== authFlow) return;
      if (result.status === "waiting") {
        await new Promise((resolve) => setTimeout(resolve, 2000));
        continue;
      }
      if (result.status !== "choose_server") throw new Error("No Plex servers owned by this account were found.");
      const select = $("#plex-server");
      select.replaceChildren(option("", "Choose a server"));
      for (const server of result.servers) select.append(option(server.id, server.name));
      $("#server-picker").hidden = false;
      $("#open-plex").hidden = true;
      $("#step-authorize").className = "step done";
      $("#step-server").className = "step active";
      setNotice("#connection-status", "Plex approved access. Choose the server that will receive playback.");
      select.focus();
      $("#select-server").onclick = () =>
        report("#connection-status", async () => {
          if (!select.value) {
            select.focus();
            throw new Error("Choose a Plex server.");
          }
          if (
            config.configured &&
            select.value !== config.server_id &&
            !(await confirmAction(
              "Change Plex server",
              "Live sync stops in both directions. Incoming mappings are removed and outgoing mappings need review. Check the webhook on the new server.",
            ))
          )
            return;
          $("#select-server").disabled = true;
          try {
            await requestPlugin("/auth/select-server", { flow_id: flow.flow_id, server_id: select.value });
            resetAuth();
            await load();
            setNotice(
              "#connection-status",
              config.mapping_review
                ? "Server connected. Review profile mappings before sending playback."
                : "Plex connection verified.",
            );
          } finally {
            $("#select-server").disabled = false;
          }
        });
      return;
    }
  } catch (error) {
    if (attempt !== authFlow) return;
    resetAuth();
    throw error;
  }
}

function activityType(row: Row): string {
  if (row.event_type === "Resume conflict" || row.event_type === "Resume correction") return row.event_type;
  if (row.event_type === "History catch-up") return "History catch-up";
  if (row.event_type === "Plex reconcile") return "Plex reconcile";
  if (row.event_type === "Watch sync") return "Watch sync";
  if (row.event_type === "Watch sync import") return "Plex import";
  if (row.event_type === "plex_webhook") return "Plex webhook";
  if (row.stage === "Historical import preview") return "History preview";
  if (row.stage?.startsWith("Historical") || row.event_type === "history_import") return "History import";
  if (row.stage === "Timeline progress" || row.event_type === "resume_position") return "Resume position";
  if (row.stage === "Watched history" || row.endpoint === "/:/scrobble") return "Completed play";
  return "Live sync";
}

function activityResult(row: Row): string {
  if (row.event_type === "Resume conflict") return "Conflict";
  if (row.event_type === "Resume correction" && (row.result === "uncertain" || row.result === "needs verification"))
    return "Needs verification";
  if (row.event_type === "Resume correction" && row.result === "accepted")
    return row.direction === "Plex → Silo" ? "Accepted by Silo" : "Accepted by Plex";
  if (row.status === "needs_verification" || row.result === "Needs verification") return "Needs verification";
  if (row.status === "failed") return "Failed";
  if (activityType(row) === "History preview") return "Preview";
  if (row.status === "imported") return "Confirmed";
  if (row.status === "marked_watched") return "Accepted by Plex";
  if (row.status === "accepted") {
    if (activityType(row) === "History import") return "Needs verification";
    if (row.direction === "Plex → Silo") return "Accepted by Silo";
    if (row.direction === "Silo → Plex") return "Accepted by Plex";
    return "Accepted";
  }
  if (row.status === "already_present" || row.status === "skipped") return "Skipped";
  if (row.code)
    return (
      (
        {
          received: "Received",
          completed: "Completed",
          progress_written: row.direction === "Plex → Silo" ? "Accepted by Silo" : "Accepted by Plex",
          watched_written: "Confirmed",
          unwatched_written: "Confirmed",
          preview: "Preview",
          unmapped_account: "Skipped",
          unmapped_profile: "Skipped",
          no_match: "Skipped",
          skipped: "Skipped",
          write_refused: "Failed",
          failed: "Failed",
        } as Record<string, string>
      )[row.code] || "Recorded"
    );
  const outcome = [row.result, row.outcome].join(" ").toLowerCase();
  if (outcome.includes("verification")) return "Needs verification";
  if (/failed|retry|rejected/.test(outcome)) return "Failed";
  if (/preview|dry run/.test(outcome) || activityType(row) === "History preview") return "Preview";
  if (/confirmed|imported/.test(outcome)) return "Confirmed";
  if (/skip|not attempted|no write|already/.test(outcome)) return "Skipped";
  return "Recorded";
}

function element(tag: string, value = "", className = ""): HTMLElement {
  const node = document.createElement(tag);
  node.textContent = value;
  node.className = className;
  return node;
}

function activityLabel(row: Row): string {
  return activityActions[row.code] || activityResult(row);
}

function positionLabel(milliseconds: number): string {
  const seconds = Math.floor(milliseconds / 1000);
  const time = [Math.floor(seconds / 60) % 60, seconds % 60].map((part) => String(part).padStart(2, "0")).join(":");
  return seconds >= 3600 ? Math.floor(seconds / 3600) + ":" + time : time;
}

function renderActivity(): void {
  const list = $("#activity-list");
  list.replaceChildren();
  const search = $("#activity-search").value.trim().toLowerCase();
  const type = $("#activity-type").value;
  const result = $("#activity-result").value;
  const direction = $("#activity-direction").value;
  const activity: Row[] = config.activity || [];
  const entries = [...activity]
    .reverse()
    .filter(
      (row) =>
        (!direction || row.direction === direction) &&
        (!type || activityType(row) === type) &&
        (!result || activityResult(row) === result) &&
        (!activityProfile || profileKey(row) === activityProfile) &&
        (!activityAccount || String(row.plex_account_id) === activityAccount) &&
        [playbackTitle(row), siloDestination(row), row.plex_account].join(" ").toLowerCase().includes(search),
    );
  const filtered = Boolean(search || type || result || direction || activityProfile || activityAccount);
  const profile =
    activityProfile &&
    (siloUsers.find((row) => profileKey(row) === activityProfile) ||
      activity.find((row) => profileKey(row) === activityProfile));
  const context = profile
    ? siloDestination(profile) || [profile.username, profile.profile_name].filter(Boolean).join(" / ")
    : activityProfile
      ? "Selected Silo profile"
      : activityAccount
        ? "Plex account " + activityAccount
        : "";
  $("#activity-context").textContent = context;
  $("#activity-context").hidden = !context;
  $("#clear-activity-filters").hidden = !filtered;
  $("#activity-count").textContent = filtered ? entries.length + " of " + activity.length + " events" : "";
  if (!entries.length)
    list.append(
      element(
        "p",
        filtered
          ? "No events match these filters."
          : "No events recorded yet. Playback and import results will appear here.",
        "empty",
      ),
    );
  for (const row of entries.slice(0, activityLimit)) {
    const item = element("article", "", "activity-item");
    const content = element("div");
    content.append(element("strong", playbackTitle(row)));
    const action = activityActions[row.code] || activityType(row);
    const outcome = activityResult(row);
    const status = element("span", outcome, "badge " + statusTone(outcome));
    const resultLine = element("div", "", "activity-result");
    resultLine.append(element("span", action), status);
    const destination = row.direction === "Plex → Silo" ? siloDestination(row) : row.plex_account;
    const route = element("div", "", "activity-route");
    route.append(element("p", row.direction, "muted"));
    if (destination) route.append(element("p", destination));
    if (row.requested_viewed_at) {
      route.append(
        element("p", "Requested play date " + dateTime.format(new Date(row.requested_viewed_at * 1000)), "muted small"),
      );
    } else if ((row.event_type === "Plex reconcile" || row.event_type === "Watch sync") && row.last_viewed_at) {
      route.append(
        element("p", "Plex played at " + dateTime.format(new Date(row.last_viewed_at * 1000)), "muted small"),
      );
    }
    if ((row.cause || row.outcome) && ["Skipped", "Failed", "Needs verification", "Conflict"].includes(outcome)) {
      resultLine.append(
        element(
          "p",
          [row.outcome, row.cause].filter((value, index, values) => value && values.indexOf(value) === index).join(" "),
          "muted",
        ),
      );
    }
    if (row.code === "unmapped_account" && row.plex_account_id && !$("#inbound-add").disabled) {
      const map = element("button", "Map this account", "btn btn-secondary");
      map.onclick = () => {
        setTab("mappings");
        addIncomingMapping(row.plex_account_id);
      };
      resultLine.append(map);
    } else if (row.code === "unmapped_account" || row.code === "unmapped_profile") {
      resultLine.append(linkTo("Review profile mappings", "#mappings"));
    } else if (outcome === "Needs verification" && activityType(row) === "History import") {
      resultLine.append(
        element(
          "p",
          "Check the play date in Plex. With an open import, use Verify in Plex. After reloading, compare the same profile and dates.",
          "muted small",
        ),
      );
      resultLine.append(linkTo("Review watch-provider setup", "#mappings"));
    } else if (outcome === "Failed" && row.direction === "Plex → Silo") {
      resultLine.append(linkTo("Review webhook and Silo access", "#live/inbound"));
    } else if (outcome === "Failed") {
      resultLine.append(linkTo("Test Plex connection", "#connection"));
    }
    if (row.previous_position_ms != null || row.requested_position_ms != null) {
      const positions = element("dl", "", "position-pair");
      const observed = row.event_type === "Resume conflict";
      const values = [
        [observed ? "Silo observed" : "Previous position", row.previous_position_ms],
        [observed ? "Plex observed" : "Requested position", row.requested_position_ms],
      ] as const;
      for (const [label, value] of values) {
        if (value != null) positions.append(element("dt", label), element("dd", positionLabel(value)));
      }
      content.append(positions);
    }
    const details = element("details", "", "tech");
    details.append(element("summary", "Technical details"));
    details.append(
      element(
        "p",
        [
          row.cause || row.outcome,
          row.endpoint,
          row.plex_rating_key && "Plex item ID " + row.plex_rating_key,
          row.plex_account_id && "Plex account ID " + row.plex_account_id,
          row.user_id && "Silo account ID " + row.user_id,
          row.profile_id && "Silo profile ID " + row.profile_id,
          row.view_count === undefined ? "" : "Plex view count: " + row.view_count,
          row.requested_viewed_at
            ? "Requested play date " + dateTime.format(new Date(row.requested_viewed_at * 1000))
            : "",
          row.last_viewed_at ? "Plex watched at " + dateTime.format(new Date(row.last_viewed_at * 1000)) : "",
        ]
          .filter(Boolean)
          .join(" · "),
      ),
    );
    content.append(details);
    const time = element(
      "time",
      row.at && Number.isFinite(Date.parse(row.at)) ? dateTime.format(new Date(row.at)) : "Time unavailable",
    );
    time.setAttribute("datetime", row.at);
    item.append(content, resultLine, route, time);
    list.append(item);
  }
  $("#more-activity").hidden = entries.length <= activityLimit;
}


function bind(selector: string, callback: () => void): void {
  $(selector).onclick = callback;
}

function confirmAction(label: string, description: string, destructive = false): Promise<boolean> {
  const dialog = $("#action-dialog") as HTMLDialogElement;
  $("#action-dialog-title").textContent = label;
  $("#action-dialog-description").textContent = description;
  const button = $("#action-dialog-confirm");
  button.textContent = label;
  button.className = "btn " + (destructive ? "btn-destructive" : "btn-primary");
  dialog.returnValue = "";
  dialog.showModal();
  return new Promise((resolve) => {
    dialog.addEventListener("close", () => resolve(dialog.returnValue === "confirm"), { once: true });
  });
}

bind("#save-options", () =>
  report("#status", async () => {
    const writesWereEnabled = config.export_enabled && !config.dry_run;
    if (
      !writesWereEnabled &&
      $("#export-enabled").checked &&
      !$("#dry-run").checked &&
      !(await confirmAction(
        "Enable Plex writes",
        "New playback events from mapped Silo profiles can update resume positions and add completed plays in Plex.",
      ))
    )
      return;
    await saveOptions();
  }),
);
for (const selector of ["#export-enabled", "#dry-run", "#first-plex-match"])
  $(selector).onchange = () => {
    if (!liveDirty) liveRevision = config.revision;
    liveDirty = true;
    updateLiveDraft();
  };
for (const selector of ["#connect-plex", "#change-server"])
  bind(selector, () => report("#connection-status", connectPlex));
bind("#cancel-plex", () => {
  resetAuth();
  applyConfig(config);
  setNotice("#connection-status", "Plex sign-in cancelled.");
  $("#connect-plex").focus();
});
bind("#test-connection", () =>
  report("#connection-status", async () => {
    applyConfig(config);
    setNotice("#connection-status", "Checking access to Plex…");
    try {
      await requestPlugin("/connection/check", {});
    } catch (error) {
      applyConfig(await requestPlugin("/config"));
      throw error;
    }
    applyConfig(await requestPlugin("/config"));
    setNotice("#connection-status", "Plex connection verified.");
  }),
);
bind("#disconnect-plex", () =>
  report("#connection-status", async () => {
    if (
      !(await confirmAction(
        "Disconnect Plex",
        "Live sync stops in both directions. Saved outgoing mappings will need review before syncing again.",
        true,
      ))
    )
      return;
    await requestPlugin("/connection/disconnect", {});
    resetAuth();
    await load();
    setNotice("#connection-status", "Plex disconnected.");
  }),
);
bind("#retry-revocations", () =>
  report("#revocation-result", async () => {
    await requestPlugin("/inbound", { action: "retry_revocations" });
    await loadIncoming();
    setNotice(
      "#revocation-result",
      incoming?.pending_revocations ? "Some key revocations are still pending." : "Pending keys revoked.",
    );
  }),
);
for (const selector of ["#activity-search", "#activity-type", "#activity-result", "#activity-direction"])
  $(selector).oninput = () => {
    activityLimit = 25;
    renderActivity();
  };
bind("#clear-activity-filters", () => {
  for (const selector of ["#activity-search", "#activity-type", "#activity-result", "#activity-direction"])
    $(selector).value = "";
  activityProfile = "";
  activityAccount = "";
  history.replaceState(null, "", "#activity");
  activityLimit = 25;
  renderActivity();
  $("#activity-search").focus();
});
bind("#more-activity", () => {
  activityLimit += 25;
  renderActivity();
});

const activityRefreshInterval = 5000;
let activityRefreshTimer: number | undefined;
const dismissedAttentionKey = "plexWatchSync.dismissedAttention";
let currentAttentionKeys = new Set<string>();

function readDismissedAttention(): Set<string> {
  try {
    const raw = localStorage.getItem(dismissedAttentionKey);
    const values = raw ? JSON.parse(raw) : [];
    return new Set(Array.isArray(values) ? values.map(String) : []);
  } catch {
    return new Set();
  }
}

function saveDismissedAttention(keys: Set<string>): void {
  try {
    localStorage.setItem(dismissedAttentionKey, JSON.stringify([...keys].slice(-500)));
  } catch {
    // Dismissal is a UI convenience; storage may be unavailable in private mode.
  }
}

type ActivityRow = Row & { code?: string; status?: string; result?: string };
type ActivityConfigResponse = { activity?: ActivityRow[] };
let activityRequest: Promise<ActivityConfigResponse> | undefined;

function activityIsVisible(): boolean {
  return !document.hidden && !$("#panel-activity").hidden;
}

async function refreshActivity(manual: boolean): Promise<void> {
  if (!manual && (!activityIsVisible() || activityRequest)) return;
  const request = activityRequest ?? requestPlugin<ActivityConfigResponse>("/config");
  activityRequest = request;
  try {
    const next = await request;
    if (
      !manual &&
      (!activityIsVisible() ||
        $("#activity-list").contains(document.activeElement) ||
        $("#activity-list details[open]"))
    )
      return;
    if (JSON.stringify(config.activity || []) !== JSON.stringify(next.activity || [])) {
      config.activity = next.activity;
      renderActivity();
      renderOverview();
    }
    if (manual) setNotice("#activity-status", "Activity refreshed.");
    else if ($("#activity-status").classList.contains("error")) setNotice("#activity-status", "");
  } finally {
    if (activityRequest === request) activityRequest = undefined;
  }
}

function updateActivityPolling(): void {
  window.clearInterval(activityRefreshTimer);
  if (!activityIsVisible()) return;
  const refresh = () => {
    refreshActivity(false).catch(() => {
      if (activityIsVisible() && !$("#activity-status").classList.contains("error")) {
        setNotice("#activity-status", "Automatic refresh failed. Retrying shortly.", true);
      }
    });
  };
  refresh();
  activityRefreshTimer = window.setInterval(refresh, activityRefreshInterval);
}

document.addEventListener("plex-sync-tab-change", updateActivityPolling);
document.addEventListener("visibilitychange", updateActivityPolling);
bind("#clear-attention", () => {
  const dismissed = readDismissedAttention();
  for (const key of currentAttentionKeys) dismissed.add(key);
  saveDismissedAttention(dismissed);
  currentAttentionKeys = new Set();
  renderOverview();
});
bind("#clear-activity", () => {
  if (
    !window.confirm(
      "Clear the activity history? Mappings, import receipts and Silo keys are preserved, but the current activity and Needs attention list will be removed.",
    )
  )
    return;
  report("#activity-status", async () => {
    await requestPlugin("/activity/clear", {});
    await refreshActivity(true);
    renderOverview();
    setNotice("#activity-status", "Activity cleared.");
  });
});
bind("#refresh-activity", () => report("#activity-status", () => refreshActivity(true)));

async function exportActivity(): Promise<void> {
  await refreshActivity(true);
  const activity = (config.activity || []).map((row) => {
    const exportedRow = { ...row };
    delete exportedRow.deduplication_key;
    return exportedRow;
  });
  const diagnosticExport = {
    format_version: 1,
    exported_at: new Date().toISOString(),
    included_entries: activity.length,
    maximum_entries: 100,
    activity,
  };
  const blob = new Blob([JSON.stringify(diagnosticExport, null, 2)], { type: "application/json" });
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = "plex-sync-activity-" + new Date().toISOString().replace(/[:.]/g, "-") + ".json";
  document.body.append(link);
  link.click();
  link.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
  setNotice(
    "#activity-status",
    "Diagnostic activity exported. It contains the latest 100 entries and no authentication tokens.",
  );
}

bind("#export-activity", () => report("#activity-status", exportActivity));

async function exportPluginLogs(): Promise<void> {
  const response = await fetch(route + "/logs", { cache: "no-store" });
  if (!response.ok) throw new Error("Could not read the plugin's captured logs.");
  const logs = await response.text();
  const blob = new Blob([logs], { type: "text/plain;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = "plex-sync-plugin-logs-" + new Date().toISOString().replace(/[:.]/g, "-") + ".log";
  document.body.append(link);
  link.click();
  link.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
  setNotice(
    "#activity-status",
    "Raw plugin logs exported. The file contains up to 512 KB captured since the plugin process started.",
  );
}

bind("#export-plugin-logs", () => report("#activity-status", exportPluginLogs));

type IncomingMapping = { plex_id: string; silo_id: string; profile_id: string };
type OutgoingMapping = {
  user_id: string;
  profile_id: string;
  plex_account_id: string;
  plex_account_type?: string;
  plex_home_pin?: string;
  plex_home_pin_set?: boolean;
  watch_sync_key_set?: boolean;
  watch_sync_last_exchanged_at?: string;
  watch_sync_import?: {
    last_read_at?: string;
    watched_items?: number;
    progress_items?: number;
    cursor?: string;
    last_error?: string;
    snapshot_complete?: boolean;
  };
};
type ProfileMappingsPatch = {
  revision: number;
  inbound_revision: number;
  inbound_mappings?: IncomingMapping[];
  mappings?: OutgoingMapping[];
};
type MappingDirection = "both" | "incoming" | "outgoing";
type ProfileMappingDraft = IncomingMapping & {
  direction: MappingDirection;
  plex_kind?: string;
  pin?: string;
  pinSaved?: boolean;
  watch_sync_key_set?: boolean;
  watch_sync_last_exchanged_at?: string;
  watch_sync_import?: OutgoingMapping["watch_sync_import"];
};
const directionLabels = { both: "Both directions", incoming: "Plex → Silo", outgoing: "Silo → Plex" };
type IncomingSettings = {
  enabled: boolean;
  rows: IncomingMapping[];
  secret?: string;
  revision?: number;
  generated_at?: string;
  last_delivery_at?: string;
  pending_revocations?: number;
  revocation_error?: string;
};
let incoming: IncomingSettings | undefined;
let incomingDirty = false;
let incomingOptionsDirty = false;
let incomingRevision = 0;
let mappingInboundRevision = 0;
let incomingSaveInProgress = false;
let directorySequence = 0;
let mappingSaveInProgress = false;

$("#activity-type").append(new Option("Watch sync", "Watch sync"));

const activityActions: Record<string, string> = {
  received: "Webhook received",
  completed: "Completed",
  progress_written: "Resume position updated",
  watched_written: "Marked as watched",
  unwatched_written: "Marked as unwatched",
  unmapped_account: "Plex account not mapped",
  unmapped_profile: "Silo profile not mapped",
  no_match: "No matching item",
  preview: "Preview checked",
  write_refused: "Write refused",
};

function statusTone(outcome: string): string {
  return outcome === "Confirmed"
    ? "success"
    : outcome === "Failed"
      ? "danger"
      : outcome === "Needs verification"
        ? "warning"
        : "";
}

function playbackTitle(row: Row): string {
  const title = row.media || row.title || activityType(row);
  const episode =
    row.season_number != null && row.episode_number != null
      ? "S" + String(row.season_number).padStart(2, "0") + "E" + String(row.episode_number).padStart(2, "0")
      : "";
  return [row.series_title, episode, title].filter(Boolean).join(" · ");
}

function siloDestination(row: Row): string {
  const profile = siloUsers.find(
    (user) => String(user.user_id) === row.user_id && String(user.profile_id) === row.profile_id,
  );
  const homonyms =
    profile &&
    new Set(siloUsers.filter((user) => user.username === profile.username).map((user) => user.user_id)).size > 1;
  return profile
    ? (profile.username || row.user) +
        (homonyms ? " (ID " + row.user_id + ")" : "") +
        " / " +
        (profile.profile_name || row.profile)
    : [row.user, row.profile].filter(Boolean).join(" / ");
}

function setBadge(selector: string, label: string, tone = ""): void {
  const badge = $(selector);
  badge.textContent = label;
  badge.classList.remove("success", "warning", "danger");
  if (tone) badge.classList.add(tone);
}

function displayDate(value?: string): string {
  return value && Date.parse(value) > 0 ? dateTime.format(new Date(value)) : "";
}

function contextLink(path: string, filters: Record<string, string | undefined>): string {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(filters)) {
    if (value) params.set(key, value);
  }
  return "#" + path + (params.size ? "?" + params : "");
}

function activityLink(row: Row): string {
  return contextLink("activity", {
    direction: row.direction,
    profile: row.user_id && row.profile_id ? profileKey(row) : "",
    account: !row.profile_id ? row.plex_account_id : "",
    type: activityType(row),
    result: activityResult(row),
  });
}

function linkTo(label: string, href: string): HTMLAnchorElement {
  const link = document.createElement("a");
  link.className = "link";
  link.textContent = label;
  link.href = href;
  return link;
}

function renderOverview(): void {
  if (!settingsLoaded) return;
  const activity: Row[] = [...(config.activity || [])].reverse();
  const mappings = savedProfileMappings();
  const outbound = activity.find(
    (row) =>
      row.direction === "Silo → Plex" &&
      !activityType(row).startsWith("History") &&
      !activityType(row).startsWith("Resume correction") &&
      row.outcome !== "Skipped: duplicate or out-of-order event ignored" &&
      !(row.stage === "Watched history" && row.result === "Not attempted"),
  );
  const inbound =
    incoming &&
    activity.find(
      (row) =>
        row.direction === "Plex → Silo" &&
        row.event_type !== "Resume correction" &&
        (!incoming.generated_at || Date.parse(row.at) >= Date.parse(incoming.generated_at)),
    );
  const deliveryAt = displayDate(incoming?.last_delivery_at);
  const received = inbound
    ? activityLabel(inbound) + " · " + playbackTitle(inbound)
    : deliveryAt
      ? "No playback outcome recorded for this URL."
      : incoming
        ? "No webhook received yet."
        : "Webhook status unavailable.";
  $("#overview-delivery").textContent = deliveryAt ? "Last webhook received " + deliveryAt : "";
  $("#inbound-result").textContent = [
    deliveryAt ? "Last webhook received " + deliveryAt + "." : "",
    received,
    inbound && (inbound.cause || inbound.outcome),
  ]
    .filter(Boolean)
    .join(" ");
  $("#overview-inbound-result").textContent = received;
  $("#overview-inbound-link").href = inbound ? activityLink(inbound) : "#live/inbound";
  $("#overview-inbound-link").textContent = inbound ? "View playback result" : "Webhook setup and result";
  const inboundMode = !incoming
    ? "Unavailable"
    : !config.configured
      ? "Connect Plex"
      : incoming.enabled
        ? "Live sync on"
        : "Live sync off";
  const inboundTone = inboundMode === "Live sync on" ? "success" : inboundMode === "Unavailable" ? "warning" : "";
  for (const selector of ["#inbound-mode", "#overview-inbound-mode"]) {
    setBadge(selector, inboundMode, inboundTone);
  }
  $("#overview-outbound-result").textContent = outbound
    ? activityLabel(outbound) + " · " + playbackTitle(outbound)
    : "No live playback event recorded yet.";
  $("#overview-outbound-link").hidden = !outbound;
  if (outbound) $("#overview-outbound-link").href = activityLink(outbound);

  const checkedAt = displayDate(config.connection_checked_at);
  const connection = !config.configured
    ? "Not connected"
    : config.connection_error
      ? "Connection failed"
      : checkedAt
        ? "Verified"
        : "Not verified";
  $("#overview-server").textContent = config.configured ? config.server_name || "Plex server" : "Plex server";
  $("#connection-state").textContent = config.connection_error
    ? config.connection_error
    : config.configured
      ? checkedAt
        ? "Plex server owner · Connection checked " + checkedAt
        : "Plex server owner · Run a connection check to verify access."
      : "Connect the Plex server owner account.";
  $("#connection-state").classList.toggle("success", connection === "Verified");
  $("#connection-state").classList.toggle("error", connection === "Connection failed");
  $("#overview-connection-check").textContent = checkedAt ? "Last verified " + checkedAt : "";
  setBadge(
    "#connection-badge",
    connection,
    connection === "Verified" ? "success" : connection === "Connection failed" ? "danger" : "",
  );
  const siloStatus = siloAccessLabel();
  $("#overview-silo").textContent = siloStatus;
  $("#silo-key-status").textContent = siloStatus;

  const profiles = $("#overview-profiles");
  profiles.replaceChildren();
  $("#mapping-count").textContent = mappings.length
    ? mappings.length + (mappings.length === 1 ? " profile mapped" : " profiles mapped")
    : "No profile mappings saved.";
  for (const mapping of mappings.slice(0, 5)) {
    const item = element("li", "", "overview-profile");
    const profile = siloUsers.find(
      (row) => profileKey(row) === profileKey({ user_id: mapping.silo_id, profile_id: mapping.profile_id }),
    );
    const account = plexUsers.find(
      (row) =>
        String(row.account_id) === mapping.plex_id && (!mapping.plex_kind || plexKind(row) === mapping.plex_kind),
    );
    const source = profile?.profile_name || "Profile " + mapping.profile_id;
    const names = element("div");
    names.append(
      element("strong", source),
      element(
        "p",
        [profile?.username, account?.username || "Plex account " + mapping.plex_id].filter(Boolean).join(" · "),
        "muted",
      ),
    );
    const actions = element("div", "", "overview-profile-actions");
    const direction = { both: "Silo ↔ Plex", incoming: "Plex → Silo", outgoing: "Silo → Plex" }[mapping.direction];
    actions.append(
      element("span", direction, "badge"),
      linkTo(
        "Activity",
        contextLink("activity", {
          profile: profileKey({ user_id: mapping.silo_id, profile_id: mapping.profile_id }),
        }),
      ),
    );
    actions.lastElementChild?.setAttribute("aria-label", "Activity for " + source);
    item.append(names, actions);
    profiles.append(item);
  }

  // Only the latest outcome for a given profile, media and action is actionable here.
  const issues = $("#overview-issues");
  issues.replaceChildren();
  const seen = new Set<string>();
  const dismissed = readDismissedAttention();
  currentAttentionKeys = new Set<string>();
  for (const row of activity) {
    const key = JSON.stringify([
      row.direction,
      row.user_id || row.user,
      row.profile_id || row.profile,
      row.plex_account_id || row.plex_account,
      row.plex_rating_key || playbackTitle(row),
      activityType(row),
    ]);
    if (seen.has(key)) continue;
    seen.add(key);
    const issueKey = String(row.deduplication_key || key + "|" + (row.at || ""));
    if (dismissed.has(issueKey)) continue;
    const result = activityResult(row);
    if (
      !["Failed", "Needs verification", "Conflict"].includes(result) &&
      !["unmapped_account", "unmapped_profile"].includes(row.code)
    )
      continue;
    const item = element("li", "", "issue-row");
    const identity = [
      row.direction,
      siloDestination(row) || row.plex_account || (row.plex_account_id && "Plex account " + row.plex_account_id),
    ]
      .filter(Boolean)
      .join(" · ");
    const diagnostic = linkTo(playbackTitle(row), activityLink(row));
    diagnostic.classList.add("issue-title");
    item.append(
      element("span", result, "badge " + statusTone(result)),
      diagnostic,
      element("p", identity, "muted small"),
    );
    issues.append(item);
    currentAttentionKeys.add(issueKey);
    if (issues.childElementCount === 3) break;
  }
  $("#overview-attention").hidden = !issues.childElementCount;
  $("#clear-attention").hidden = !issues.childElementCount;

  const verifiedLive = Boolean(
    (outbound && ["Confirmed", "Accepted by Plex", "Preview"].includes(activityResult(outbound))) ||
      (inbound && ["Confirmed", "Accepted by Silo"].includes(activityResult(inbound))),
  );
  const configuredFlow = Boolean(
    config.configured && ((config.export_enabled && savedMappings.length) || incoming?.enabled),
  );
  const setup = !config.configured
    ? ["Connect Plex", "#connection", "Authorize the Plex server owner and choose a server."]
    : config.mapping_review
      ? ["Review mappings", "#mappings", "Confirm that your saved profiles still point to the intended Plex accounts."]
      : !checkedAt || config.connection_error
        ? ["Test Plex connection", "#connection", "Verify that the plugin can reach the selected server."]
        : !mappings.length
          ? siloAPIKeySet || siloUsers.length
            ? [
                "Map a profile",
                "#mappings",
                "Choose which profiles and accounts should sync, then select their directions.",
              ]
            : [
                "Check Silo access",
                "#connection/silo",
                "Configure Silo API access to load all profiles, or use a profile already observed by the plugin.",
              ]
          : !configuredFlow
            ? [
                "Configure live playback",
                "#live",
                "Choose a live playback direction. Watched-history import and export are managed in each Silo profile’s Watch Provider settings.",
              ]
            : !verifiedLive
              ? [
                  "Check first playback",
                  activity.length ? "#activity" : "#live",
                  "Play and stop a movie or episode in a mapped profile, then check its result.",
                ]
              : undefined;
  $("#overview-setup").hidden = !setup;
  $("#overview-details").hidden = false;
  $("#setup-checklist").hidden = !setup;
  $("#next-action").hidden = !setup;
  $("#retry-load").hidden = true;
  if (!setup) return;
  $("#setup-title").textContent =
    config.mapping_review || config.connection_error ? "Review your setup" : "Set up Plex Watch Sync";
  $("#next-step").textContent = setup[2];
  $("#next-action").href = setup[1];
  $("#next-action").textContent = setup[0];
  const steps: [string, boolean, string][] = [
    [
      "#setup-plex",
      Boolean(checkedAt && !config.connection_error),
      config.configured ? "Server saved" : "Owner authorization",
    ],
    ["#setup-profiles", Boolean(mappings.length && !config.mapping_review), "Choose sync directions"],
    ["#setup-live", verifiedLive, "Play a mapped item"],
  ];
  const current = steps.findIndex(([, complete]) => !complete);
  steps.forEach(([selector, complete, pending], index) => {
    const step = $(selector);
    step.dataset.state = complete ? "complete" : index === current ? "current" : "pending";
    step.querySelector("small").textContent = complete ? "Complete" : pending;
    if (index === current) step.setAttribute("aria-current", "step");
    else step.removeAttribute("aria-current");
  });
}

function updateLiveDraft(): void {
  $("#live-dirty").textContent = liveDirty ? "Unsaved changes" : "";
  $("#discard-options").disabled = !liveDirty;
  $("#save-options").disabled = !liveDirty || !config.configured || config.mapping_review || !savedMappings.length;
}

function showConflictRecovery(selector: string): void {
  const notice = $(selector);
  const recover = element("button", "Review saved settings", "btn btn-secondary");
  recover.onclick = () =>
    report(selector, async () => {
      const [latest, latestIncoming] = await Promise.all([requestPlugin("/config"), requestPlugin("/inbound")]);
      const prior = config;
      applyConfig(latest);
      incoming = latestIncoming as IncomingSettings;
      const summary =
        selector === "#incoming-status"
          ? "Saved mappings:\n" + (savedProfileMappings().map(mappingPair).join("\n") || "None")
          : selector === "#status"
            ? "Saved outgoing settings: live " +
              (latest.export_enabled ? "on" : "off") +
              ", preview " +
              (latest.dry_run ? "on" : "off") +
              ", use first Plex match " +
              (latest.use_first_plex_match ? "on" : "off")
            : "Saved incoming settings: live " + (incoming.enabled ? "on" : "off");
      if (
        prior.server_id !== latest.server_id ||
        !confirm(summary + "\n\nKeep your draft and allow it to replace these saved settings when you save again?")
      ) {
        setNotice(selector, "Your draft is kept. Discard to load the saved settings.");
        return;
      }
      if (selector === "#incoming-status") {
        mappingRevision = latest.revision;
        mappingInboundRevision = incoming.revision || 0;
      } else if (selector === "#status") liveRevision = latest.revision;
      else incomingRevision = incoming.revision || 0;
      setNotice(selector, "Your draft is kept. Review it, then save again to apply the changes.");
    });
  notice.append(document.createTextNode(" "), recover);
}

function enhanceDirectories(root: HTMLElement): void {
  for (const select of root.querySelectorAll("select")) {
    if (select.dataset.directory) {
      select.dispatchEvent(new Event("directory-updated"));
      continue;
    }
    select.dataset.directory = "true";
    select.hidden = true;
    const label = select.labels?.[0]?.textContent || "Choose an account or profile";
    const wrapper = element("div", "", "directory");
    const trigger = element("button", "", "btn btn-secondary directory-trigger");
    const popup = element("div", "", "directory-popup");
    const search = document.createElement("input");
    const options = element("div", "", "directory-options");
    const empty = element("p", "No matching results.", "muted small");
    const id = "directory-" + ++directorySequence;
    trigger.setAttribute("aria-expanded", "false");
    trigger.setAttribute("aria-controls", id);
    search.type = "search";
    search.className = "input";
    search.placeholder = "Search";
    search.setAttribute("aria-label", "Search " + label.toLowerCase());
    search.setAttribute("role", "combobox");
    search.setAttribute("aria-controls", id + "-options");
    search.setAttribute("aria-expanded", "true");
    options.id = id + "-options";
    options.setAttribute("role", "listbox");
    options.setAttribute("aria-label", label);
    popup.id = id;
    popup.hidden = true;
    popup.append(search, options, empty);
    wrapper.append(trigger, popup);
    const field = select.parentElement instanceof HTMLLabelElement ? select.parentElement : select;
    field.after(wrapper);
    let active = 0;
    let visible: HTMLOptionElement[] = [];

    function update(): void {
      const selected = select.selectedOptions[0];
      trigger.textContent = selected?.textContent || label;
      trigger.setAttribute("aria-label", label + ": " + trigger.textContent);
      trigger.toggleAttribute("disabled", select.disabled);
      if (select.hasAttribute("aria-invalid")) trigger.setAttribute("aria-invalid", "true");
      else trigger.removeAttribute("aria-invalid");
    }
    function close(restore: boolean): void {
      popup.hidden = true;
      trigger.setAttribute("aria-expanded", "false");
      if (restore) trigger.focus();
    }
    function choose(index: number): void {
      if (!visible[index]) return;
      select.value = visible[index].value;
      select.dispatchEvent(new Event("change", { bubbles: true }));
      update();
      close(true);
    }
    function highlight(index: number, scroll = true): void {
      active = Math.max(0, Math.min(index, visible.length - 1));
      const rows = [...options.querySelectorAll<HTMLElement>(".directory-option")];
      rows.forEach((row, position) => row.setAttribute("aria-selected", String(position === active)));
      if (rows[active]) {
        search.setAttribute("aria-activedescendant", rows[active].id);
        if (scroll) rows[active].scrollIntoView({ block: "nearest" });
      } else search.removeAttribute("aria-activedescendant");
    }
    function render(): void {
      options.replaceChildren();
      const query = search.value.trim().toLowerCase();
      const choices = [...select.options].filter(
        (item) => item.value && !item.disabled && !item.text.startsWith("Unavailable"),
      );
      const names = new Map<string, number>();
      for (const choice of choices) names.set(choice.text, (names.get(choice.text) || 0) + 1);
      const display = (choice: HTMLOptionElement) =>
        choice.text + ((names.get(choice.text) || 0) > 1 ? " · ID " + choice.value.split("|").at(-1) : "");
      visible = choices.filter((item) => display(item).toLowerCase().includes(query));
      let group = "";
      visible.forEach((choice, index) => {
        const nextGroup = choice.parentElement instanceof HTMLOptGroupElement ? choice.parentElement.label : "";
        if (nextGroup && nextGroup !== group) options.append(element("div", nextGroup, "directory-group"));
        group = nextGroup;
        const row = element("div", display(choice), "directory-option");
        row.id = id + "-choice-" + index;
        row.setAttribute("role", "option");
        row.onpointerdown = (event) => event.preventDefault();
        row.onclick = () => choose(index);
        options.append(row);
      });
      empty.hidden = visible.length > 0;
      highlight(
        Math.max(
          visible.findIndex((item) => item.selected),
          0,
        ),
        false,
      );
    }
    function open(): void {
      popup.hidden = false;
      trigger.setAttribute("aria-expanded", "true");
      search.value = "";
      render();
      search.focus();
      highlight(active);
    }
    trigger.onclick = () => (popup.hidden ? open() : close(true));
    trigger.onkeydown = (event) => {
      if (event.key === "ArrowDown" || event.key === "ArrowUp") {
        event.preventDefault();
        open();
      }
    };
    search.oninput = render;
    search.onkeydown = (event) => {
      if (event.key === "Escape") close(true);
      else if (event.key === "Enter") choose(active);
      else if (event.key === "ArrowDown") highlight(active + 1);
      else if (event.key === "ArrowUp") highlight(active - 1);
      else return;
      event.preventDefault();
    };
    wrapper.addEventListener("focusout", (event) => {
      if (!wrapper.contains(event.relatedTarget as Node)) close(false);
    });
    select.addEventListener("change", update);
    select.addEventListener("directory-updated", update);
    update();
  }
}

function mappingValues(row: Element): ProfileMappingDraft {
  const value = (selector: string) => row.querySelector<HTMLInputElement | HTMLSelectElement>(selector)!.value;
  const selectedPlex = value(".inbound-plex");
  const [plex_kind, canonicalID] = selectedPlex.split("|");
  const { savedPlexChoice, savedPlexID } = (row as HTMLElement).dataset;
  const plex_id = selectedPlex === savedPlexChoice ? savedPlexID : canonicalID;
  return {
    plex_id: plex_id || "",
    plex_kind,
    silo_id: value(".inbound-silo"),
    profile_id: value(".inbound-profile"),
    direction: value(".mapping-direction") as MappingDirection,
    pin: value(".plex-home-pin"),
    pinSaved: (row as HTMLElement).dataset.pinSaved === "true",
  };
}

function plexKind(account: Row): string {
  return account.owner ? "owner" : account.home ? "home" : "shared";
}

function savedProfileMappings(): ProfileMappingDraft[] {
  const rows: ProfileMappingDraft[] = (incoming?.rows || []).map((row) => ({ ...row, direction: "incoming" }));
  for (const mapping of savedMappings) {
    const reciprocal = rows.find(
      (row) =>
        row.direction === "incoming" &&
        row.plex_id === mapping.plex_account_id &&
        row.silo_id === mapping.user_id &&
        row.profile_id === mapping.profile_id,
    );
    if (reciprocal) {
      reciprocal.direction = "both";
      reciprocal.plex_kind = mapping.plex_account_type || "shared";
      reciprocal.pinSaved = mapping.plex_home_pin_set;
      reciprocal.watch_sync_key_set = mapping.watch_sync_key_set;
      reciprocal.watch_sync_last_exchanged_at = mapping.watch_sync_last_exchanged_at;
      reciprocal.watch_sync_import = mapping.watch_sync_import;
    } else {
      rows.push({
        plex_id: mapping.plex_account_id,
        silo_id: mapping.user_id,
        profile_id: mapping.profile_id,
        plex_kind: mapping.plex_account_type || "shared",
        direction: "outgoing",
        pinSaved: mapping.plex_home_pin_set,
        watch_sync_key_set: mapping.watch_sync_key_set,
        watch_sync_last_exchanged_at: mapping.watch_sync_last_exchanged_at,
        watch_sync_import: mapping.watch_sync_import,
      });
    }
  }
  return rows;
}

function mappingPair(mapping: ProfileMappingDraft): string {
  const arrow = mapping.direction === "both" ? "↔" : mapping.direction === "outgoing" ? "←" : "→";
  return incomingPair(mapping).replace(" → Silo · ", " " + arrow + " Silo · ");
}

function incomingPair(mapping: IncomingMapping & { plex_kind?: string }): string {
  const candidates = plexUsers.filter(
    (account) => String(account.account_id) === mapping.plex_id || account.account_ids?.includes(mapping.plex_id),
  );
  const plex =
    candidates.find((account) => plexKind(account) === mapping.plex_kind) ||
    candidates.find((account) => String(account.account_id) === mapping.plex_id) ||
    candidates[0];
  const silo = siloUsers.find((user) => String(user.user_id) === mapping.silo_id);
  const profile = siloUsers.find(
    (user) => String(user.user_id) === mapping.silo_id && String(user.profile_id) === mapping.profile_id,
  );
  const plexName = plex?.username || (mapping.plex_id ? "Account " + mapping.plex_id : "Choose account");
  const kind = mapping.plex_kind || (plex ? plexKind(plex) : "");
  const kindLabel = kind === "owner" ? "Owner" : kind === "home" ? "Plex Home" : "Shared";
  const plexDetail =
    plex && plexUsers.filter((account) => account.username === plexName).length > 1
      ? " (" + kindLabel + ", ID " + mapping.plex_id + ")"
      : "";
  const siloName = silo?.username || (mapping.silo_id ? "Account " + mapping.silo_id : "Choose account");
  const siloDetail =
    silo && new Set(siloUsers.filter((user) => user.username === siloName).map((user) => user.user_id)).size > 1
      ? " (ID " + mapping.silo_id + ")"
      : "";
  return (
    "Plex · " +
    plexName +
    plexDetail +
    " → Silo · " +
    siloName +
    siloDetail +
    " / " +
    (profile?.profile_name || (mapping.profile_id ? "Profile " + mapping.profile_id : "Choose profile"))
  );
}

function incomingRow(mapping: ProfileMappingDraft): HTMLElement {
  const row = element("div", "", "mapping-card");
  const source = element("div", "", "mapping-side");
  const target = element("div", "", "mapping-side");
  const pair = element("p", mappingPair(mapping), "mapping-identity");
  pair.style.gridColumn = "1 / -1";
  function field(parent: HTMLElement, name: string, className: string): HTMLSelectElement {
    const label = element("label", name);
    const select = document.createElement("select");
    select.className = className;
    select.id = className + "-" + ++directorySequence;
    label.setAttribute("for", select.id);
    select.append(option("", "Choose " + name.toLowerCase()));
    parent.append(label, select);
    return select;
  }
  function preserve(select: HTMLSelectElement, value: string): void {
    if (value && ![...select.options].some((choice) => choice.value === value)) {
      const unavailable = option(value, "Unavailable · ID " + value);
      unavailable.dataset.unavailable = "true";
      unavailable.disabled = true;
      select.append(unavailable);
    }
    select.value = value;
  }
  const plex = field(source, "Plex account", "inbound-plex");
  const groups = new Map<string, HTMLOptGroupElement>();
  const plexLabel = (account: Row): string =>
    (account.username || "Plex account " + account.account_id) +
    " · " +
    (account.owner ? "Server owner" : account.home ? "Plex Home" : "Shared account");
  for (const account of plexUsers) {
    const kind = account.owner ? "Server owner" : account.home ? "Plex Home" : "Shared accounts";
    if (!groups.has(kind)) {
      const group = document.createElement("optgroup");
      group.label = kind;
      groups.set(kind, group);
      plex.append(group);
    }
    const label = plexLabel(account);
    const duplicate = plexUsers.some((other) => other !== account && plexLabel(other) === label);
    groups
      .get(kind)!
      .append(
        option(plexKind(account) + "|" + account.account_id, duplicate ? label + " · ID " + account.account_id : label),
      );
  }
  const matchingAccounts = plexUsers.filter(
    (account) => String(account.account_id) === mapping.plex_id || account.account_ids?.includes(mapping.plex_id),
  );
  const selectedAccount =
    matchingAccounts.find((account) => plexKind(account) === mapping.plex_kind) || matchingAccounts[0];
  const selectedKind =
    mapping.plex_kind === "home" ? "home" : selectedAccount ? plexKind(selectedAccount) : mapping.plex_kind || "shared";
  const selectedValue = mapping.plex_id ? selectedKind + "|" + (selectedAccount?.account_id || mapping.plex_id) : "";
  // Legacy Home mappings can use an ID that Plex now lists only as shared.
  if (
    selectedKind === "home" &&
    selectedAccount &&
    plexKind(selectedAccount) === "shared" &&
    ![...plex.options].some((choice) => choice.value === selectedValue)
  ) {
    plex.append(option(selectedValue, (selectedAccount.username || "Plex account") + " · Plex Home (saved)"));
  }
  preserve(plex, selectedValue);
  row.dataset.savedPlexChoice = selectedValue;
  row.dataset.savedPlexID = mapping.plex_id;
  const silo = field(target, "Silo account", "inbound-silo");
  const siloAccounts = [...new Map(siloUsers.map((user) => [String(user.user_id), user])).values()];
  for (const user of siloAccounts) {
    const duplicate = siloAccounts.some((other) => other !== user && other.username === user.username);
    const label = user.username
      ? user.username + (duplicate ? " · ID " + user.user_id : "")
      : "Silo account " + user.user_id;
    silo.append(option(String(user.user_id), label));
  }
  preserve(silo, mapping.silo_id);
  const profile = field(target, "Silo profile", "inbound-profile");
  function showProfiles(selected = ""): void {
    profile.replaceChildren(option("", "Choose a profile"));
    const profiles = siloUsers.filter((user) => String(user.user_id) === silo.value);
    for (const user of profiles) {
      const duplicate = profiles.some((other) => other !== user && other.profile_name === user.profile_name);
      const label = user.profile_name
        ? user.profile_name + (duplicate ? " · ID " + user.profile_id : "")
        : "Profile " + user.profile_id;
      profile.append(option(String(user.profile_id), label));
    }
    preserve(profile, selected);
    profile.disabled = !silo.value;
    profile.dispatchEvent(new Event("directory-updated"));
  }
  silo.onchange = () => showProfiles();
  showProfiles(mapping.profile_id);
  if (mapping.watch_sync_key_set !== undefined) {
    const watchSync = element("div", "", "watch-sync-key");
    watchSync.append(
      element(
        "p",
        mapping.watch_sync_key_set
          ? "Plex Watch Provider connection key is ready. Connect it in this Silo profile’s Settings → Watch Providers → Plex. Replacing the key requires reconnecting the provider."
          : "No Plex Watch Provider connection key yet. Create one for this profile, then connect it in Settings → Watch Providers → Plex.",
        "muted small",
      ),
    );
    if (mapping.watch_sync_key_set && !mapping.watch_sync_last_exchanged_at) {
      watchSync.append(element("p", "The key has not connected to Silo yet.", "notice warning"));
    } else if (mapping.watch_sync_last_exchanged_at) {
      watchSync.append(
        element(
          "p",
          "Last connected " + dateTime.format(new Date(mapping.watch_sync_last_exchanged_at)) + ".",
          "muted small",
        ),
      );
    }
    if (mapping.watch_sync_import) {
      const summary = mapping.watch_sync_import;
      const parts = [
        "Last Silo read " + (summary.last_read_at ? dateTime.format(new Date(summary.last_read_at)) : "unknown"),
        (summary.watched_items || 0) + " watched",
        (summary.progress_items || 0) + " resume positions",
        summary.snapshot_complete ? "full snapshot" : "incremental traversal",
      ];
      if (summary.last_error) parts.push("Last import error: " + summary.last_error);
      watchSync.append(element("p", parts.join(" · "), summary.last_error ? "message warning" : "muted small"));
    }
    watchSync.append(
      element(
        "p",
        "Enable Import watched history and Import paused progress in this Silo profile’s Watch Provider settings. Plex Watch Sync cannot change those switches.",
        "muted small",
      ),
    );
    const createKey = element(
      "button",
      mapping.watch_sync_key_set ? "Replace connection key" : "Create connection key",
      "btn btn-secondary",
    );
    createKey.type = "button";
    createKey.onclick = async () => {
      createKey.disabled = true;
      try {
        const current = mappingValues(row);
        const result = await requestPlugin<{ key: string; revision?: number }>("/watch-key", {
          action: "create",
          user_id: current.silo_id,
          profile_id: current.profile_id,
          plex_account_id: current.plex_id,
          plex_account_type: current.plex_kind || "shared",
          revision: config.revision || 0,
        });
        mapping.watch_sync_key_set = true;
        for (const saved of savedMappings) {
          if (
            saved.user_id === current.silo_id &&
            saved.profile_id === current.profile_id &&
            saved.plex_account_id === current.plex_id
          ) {
            saved.watch_sync_key_set = true;
          }
        }
        if (result.revision) config.revision = result.revision;
        const secret = element("div", "", "watch-sync-secret");
        secret.append(
          element(
            "p",
            "Copy this key, then connect it in the mapped Silo profile: Settings → Watch Providers → Plex → Connect. It will not be shown again.",
            "muted small",
          ),
        );
        const value = document.createElement("input");
        value.readOnly = true;
        value.className = "input";
        value.value = result.key;
        const copy = element("button", "Copy", "btn btn-secondary");
        copy.type = "button";
        copy.onclick = () => {
          void navigator.clipboard?.writeText(result.key);
          copy.textContent = "Copied";
        };
        secret.append(value, copy);
        watchSync.replaceChildren(secret);
        setNotice("#incoming-status", "Watch-sync key created. Paste it into Silo now; it is not stored in the page.");
      } catch (error) {
        setNotice("#incoming-status", (error as Error).message, true);
      } finally {
        createKey.disabled = false;
      }
    };
    const keyActions = element("div", "", "actions");
    keyActions.append(createKey);
    if (mapping.watch_sync_key_set) {
      const resync = element("button", "Full resync", "btn btn-secondary");
      resync.type = "button";
      resync.onclick = async () => {
        if (
          !window.confirm(
            "Force a complete Plex snapshot for this profile on the next sync? Nothing is removed from Silo; already imported plays are ignored.",
          )
        ) {
          return;
        }
        resync.disabled = true;
        try {
          const current = mappingValues(row);
          await requestPlugin<{ status: string }>("/watch-resync", {
            user_id: current.silo_id,
            profile_id: current.profile_id,
            plex_account_id: current.plex_id,
            plex_account_type: current.plex_kind || "shared",
            revision: config.revision || 0,
          });
          setNotice(
            "#incoming-status",
            "Full resync scheduled. Run Sync now in Silo; the next watched import will be a complete snapshot.",
          );
        } catch (error) {
          setNotice("#incoming-status", (error as Error).message, true);
        } finally {
          resync.disabled = false;
        }
      };
      keyActions.append(resync);
    }
    watchSync.append(keyActions);
    target.append(watchSync);
  }
  const direction = field(source, "Direction", "mapping-direction");
  direction.replaceChildren(...Object.entries(directionLabels).map(([key, label]) => option(key, label)));
  direction.value = mapping.direction;
  const pin = document.createElement("input");
  pin.type = "password";
  pin.className = "plex-home-pin";
  pin.id = "mapping-pin-" + ++directorySequence;
  pin.autocomplete = "new-password";
  pin.value = mapping.pin || "";
  row.dataset.pinSaved = String(Boolean(mapping.pinSaved));
  const pinLabel = element("label", "Plex Home PIN (if required)");
  pinLabel.setAttribute("for", pin.id);
  pin.placeholder = mapping.pinSaved ? "Leave blank to keep saved PIN" : "";
  const arrow = element("span", "", "mapping-arrow");
  arrow.setAttribute("aria-hidden", "true");
  const updateDirection = () => {
    pin.hidden = pinLabel.hidden = direction.value === "incoming" || !plex.value.startsWith("home|");
    arrow.textContent = direction.value === "both" ? "↔" : direction.value === "outgoing" ? "←" : "→";
  };
  updateDirection();
  source.append(pinLabel, pin);
  pin.oninput = markIncomingDirty;
  plex.onchange = () => {
    delete row.dataset.savedPlexChoice;
    delete row.dataset.savedPlexID;
    pin.value = "";
    pin.placeholder = "";
    row.dataset.pinSaved = "false";
  };
  const remove = element("button", "Remove", "btn btn-destructive");
  remove.onclick = () => {
    const focus = row.nextElementSibling?.querySelector<HTMLElement>(".directory-trigger") || $("#inbound-add");
    row.remove();
    markIncomingDirty();
    focus.focus();
  };
  row.onchange = () => {
    pair.textContent = mappingPair(mappingValues(row));
    updateDirection();
    row.querySelector(".field-error")?.remove();
    for (const node of row.querySelectorAll("[aria-invalid]")) node.removeAttribute("aria-invalid");
    markIncomingDirty();
  };
  row.append(pair, source, arrow, target, remove);
  $("#inbound-mappings").append(row);
  enhanceDirectories(row);
  return row;
}

function showIncomingRows(rows: ProfileMappingDraft[]): void {
  $("#inbound-mappings").replaceChildren();
  for (const mapping of rows) incomingRow(mapping);
  updateIncomingDraft();
}

function addIncomingMapping(plexID = ""): void {
  $("#incoming-search").value = "";
  markIncomingDirty();
  const row = incomingRow({ plex_id: plexID, silo_id: "", profile_id: "", direction: plexID ? "incoming" : "both" });
  updateIncomingDraft();
  row.querySelectorAll<HTMLElement>(".directory-trigger")[plexID ? 2 : 0].focus();
}

function markIncomingDirty(): void {
  if (!incomingDirty) {
    mappingRevision = config.revision;
    mappingInboundRevision = incoming?.revision || 0;
  }
  incomingDirty = true;
  updateIncomingDraft();
}

function filterIncomingMappings(): void {
  const query = $("#incoming-search").value.trim().toLowerCase();
  const rows = [...$("#inbound-mappings").children] as HTMLElement[];
  for (const row of rows) row.hidden = !mappingPair(mappingValues(row)).toLowerCase().includes(query);
  $("#incoming-empty").hidden = rows.some((row) => !row.hidden);
  $("#incoming-empty").textContent = query
    ? "No mappings match your search."
    : "Add a profile mapping to choose which Plex account syncs with each Silo profile.";
}

function updateIncomingDraft(): void {
  filterIncomingMappings();
  $("#incoming-dirty").textContent = incomingDirty ? "Unsaved changes" : "";
  $("#inbound-dirty").textContent = incomingOptionsDirty ? "Unsaved changes" : "";
  $("#inbound-save").disabled = !config.configured || !incoming || !incomingDirty || mappingSaveInProgress;
  $("#inbound-discard").disabled = !incomingDirty || mappingSaveInProgress;
  $("#inbound-save-options").disabled = !incoming || !incomingOptionsDirty;
  $("#inbound-discard-options").disabled = !incomingOptionsDirty;
  $("#inbound-add").disabled =
    mappingSaveInProgress || !config.configured || !incoming || !plexUsers.length || !siloUsers.length;
}

async function refreshMappingDirectories(): Promise<void> {
  if (incomingDirty) showIncomingRows([...$("#inbound-mappings").children].map(mappingValues));
  else if (incoming) showIncomingRows(savedProfileMappings());
  renderActivity();
  renderOverview();
}

async function loadIncoming(): Promise<void> {
  incoming = await requestPlugin<IncomingSettings>("/inbound");
  const pendingRevocations = incoming.pending_revocations ?? 0;
  $("#inbound-revocations").hidden = pendingRevocations === 0;
  $("#inbound-revocation-status").textContent =
    pendingRevocations + " Silo key revocation(s) pending. " + (incoming.revocation_error ?? "");
  if (!incomingOptionsDirty) incomingRevision = incoming.revision || 0;
  if (!incomingOptionsDirty) $("#inbound-enabled").checked = incoming.enabled;
  if (!incomingDirty) showIncomingRows(savedProfileMappings());
  $("#inbound-address").hidden = !incoming.secret;
  $("#inbound-generate").hidden = Boolean(incoming.secret);
  $("#inbound-generate").disabled = false;
  if (incoming.secret) {
    const receiver = new URL(route.replace(/\/admin\/plex-sync$/, "/plex-sync/webhook"), location.origin);
    receiver.searchParams.set("key", incoming.secret);
    $("#inbound-url").value = receiver.href;
  } else {
    $("#inbound-url").value = "";
  }
  $("#inbound-enabled").disabled = !config.configured;
  updateIncomingDraft();
  renderOverview();
  renderActivity();
}

async function saveProfileMappings(): Promise<void> {
  if (mappingSaveInProgress || !incoming) return;
  const outgoing: OutgoingMapping[] = [];
  const inbound: IncomingMapping[] = [];
  const inboundAccounts = new Map<string, ProfileMappingDraft>();
  const outgoingAccounts = new Set<string>();
  const outgoingProfiles = new Set<string>();
  for (const row of $$("#inbound-mappings .mapping-card")) {
    row.querySelector(".field-error")?.remove();
    const values = mappingValues(row);
    const fields = [...row.querySelectorAll("select")];
    const invalid = fields.find((field) => !field.value || field.selectedOptions[0]?.disabled);
    const send = values.direction !== "incoming";
    const receive = values.direction !== "outgoing";
    const account = plexUsers.find(
      (candidate) => String(candidate.account_id) === values.plex_id && plexKind(candidate) === values.plex_kind,
    );
    const aliases = [values.plex_id, ...(account?.account_ids || [])];
    const accountKey = values.plex_kind + ":" + values.plex_id;
    const profile = values.silo_id + ":" + values.profile_id;
    const duplicateInbound = receive ? aliases.map((id) => inboundAccounts.get(id)).find(Boolean) : undefined;
    const duplicateOutgoing = send && (outgoingAccounts.has(accountKey) || outgoingProfiles.has(profile));
    if (invalid || duplicateInbound || duplicateOutgoing) {
      const message = invalid
        ? "Choose an available account and profile."
        : duplicateInbound
          ? "These Plex accounts share a webhook identity. Keep Plex to Silo on only one mapping: " +
            mappingPair(duplicateInbound)
          : "This Silo profile or Plex account is already used for Silo → Plex.";
      $("#incoming-search").value = "";
      filterIncomingMappings();
      const trigger = row.querySelectorAll<HTMLElement>(".directory-trigger")[invalid ? fields.indexOf(invalid) : 0];
      trigger.setAttribute("aria-invalid", "true");
      row.append(element("p", message, "field-error"));
      trigger.focus();
      throw new Error(message);
    }
    if (receive) {
      aliases.forEach((id) => inboundAccounts.set(id, values));
      inbound.push({ plex_id: values.plex_id, silo_id: values.silo_id, profile_id: values.profile_id });
    }
    if (send) {
      outgoingAccounts.add(accountKey);
      outgoingProfiles.add(profile);
      outgoing.push({
        user_id: values.silo_id,
        profile_id: values.profile_id,
        plex_account_id: values.plex_id,
        plex_account_type: values.plex_kind,
        plex_home_pin: values.pin,
      });
    }
  }
  const inboundKeys = (rows: IncomingMapping[]) =>
    rows
      .map((row) => [row.plex_id, row.silo_id, row.profile_id].join(":"))
      .sort()
      .join(",");
  const outgoingKeys = (rows: OutgoingMapping[]) =>
    rows
      .map((row) => [row.plex_account_type || "shared", row.plex_account_id, row.user_id, row.profile_id].join(":"))
      .sort()
      .join(",");
  const changeInbound = inboundKeys(inbound) !== inboundKeys(incoming.rows || []);
  const changeOutgoing =
    outgoingKeys(outgoing) !== outgoingKeys(savedMappings) || outgoing.some((row) => row.plex_home_pin);
  mappingSaveInProgress = true;
  $("#inbound-mappings").inert = true;
  $("#inbound-add").disabled = true;
  $("#inbound-discard").disabled = true;
  $("#refresh-incoming-directory").disabled = true;
  $("#inbound-save").disabled = true;
  try {
    if (changeInbound || changeOutgoing || config.mapping_review) {
      const patch: ProfileMappingsPatch = {
        revision: mappingRevision,
        inbound_revision: mappingInboundRevision,
        ...(changeInbound ? { inbound_mappings: inbound } : {}),
        ...(changeOutgoing || config.mapping_review ? { mappings: outgoing } : {}),
      };
      await requestPlugin("/config", patch);
    }
    incomingDirty = false;
    await load();
    setNotice("#incoming-status", "Profile mappings saved.");
  } finally {
    mappingSaveInProgress = false;
    $("#inbound-mappings").inert = false;
    $("#refresh-incoming-directory").disabled = false;
    updateIncomingDraft();
    $(incomingDirty ? "#inbound-save" : "#inbound-add").focus();
  }
}

async function saveIncomingOptions(): Promise<void> {
  if (!incoming || incomingSaveInProgress) return;
  incomingSaveInProgress = true;
  $("#inbound-enabled").disabled = true;
  try {
    await requestPlugin("/inbound", {
      action: "save_options",
      revision: incomingRevision,
      enabled: $("#inbound-enabled").checked,
    });
    incomingOptionsDirty = false;
    await loadIncoming();
    setNotice("#inbound-status", "Incoming live settings saved.");
  } finally {
    incomingSaveInProgress = false;
    $("#inbound-enabled").disabled = !config.configured;
  }
}

$("#incoming-search").oninput = filterIncomingMappings;
bind("#inbound-add", () => addIncomingMapping());
bind("#inbound-save", () => report("#incoming-status", saveProfileMappings));
bind("#inbound-save-options", () => report("#inbound-status", saveIncomingOptions));
bind("#inbound-discard", () => {
  incomingDirty = false;
  showIncomingRows(savedProfileMappings());
  setNotice("#incoming-status", "Mapping changes discarded.");
});
bind("#inbound-discard-options", () => {
  incomingOptionsDirty = false;
  incomingRevision = incoming?.revision || 0;
  $("#inbound-enabled").checked = !!incoming?.enabled;
  updateIncomingDraft();
});
bind("#discard-options", () => {
  liveDirty = false;
  applyConfig(config);
  setNotice("#status", "Live settings discarded.");
});
$("#inbound-enabled").onchange = () => {
  if (!incomingOptionsDirty) incomingRevision = incoming?.revision || 0;
  incomingOptionsDirty = true;
  updateIncomingDraft();
};
bind("#inbound-generate", () =>
  report("#webhook-status", async () => {
    await requestPlugin("/inbound", { action: "generate" });
    await loadIncoming();
    $("#inbound-copy").focus();
    setNotice("#webhook-status", "Webhook URL ready. Copy it and add it in Plex.");
  }),
);
bind("#inbound-copy", () =>
  report("#webhook-status", async () => {
    try {
      await navigator.clipboard.writeText($("#inbound-url").value);
      setNotice("#webhook-status", "Webhook URL copied.");
    } catch {
      showWebhookURL(true);
      $("#inbound-url").focus();
      $("#inbound-url").select();
      throw new Error("Use your browser’s copy command to copy the selected URL.");
    }
  }),
);
function showWebhookURL(show: boolean): void {
  $("#inbound-url").type = show ? "text" : "password";
  $("#inbound-show").textContent = show ? "Hide URL" : "Show URL";
  $("#inbound-show").setAttribute("aria-pressed", String(show));
}
bind("#inbound-show", () => showWebhookURL($("#inbound-url").type === "password"));
bind("#inbound-rotate", () =>
  report("#webhook-status", async () => {
    if (
      !(await confirmAction(
        "Replace webhook URL",
        "Deliveries to the current URL will stop. Copy the replacement into Plex Web → Settings → Webhooks.",
        true,
      ))
    )
      return;
    await requestPlugin("/inbound", { action: "rotate" });
    showWebhookURL(false);
    applyConfig(await requestPlugin("/config"));
    await loadIncoming();
    $("#inbound-copy").focus();
    setNotice("#webhook-status", "Webhook URL replaced. Copy the new URL and update Plex.");
  }),
);
bind("#check-webhooks", () =>
  report("#webhook-status", async () => {
    const check = await requestPlugin("/plex-webhooks");
    setNotice(
      "#webhook-status",
      [
        check.registered
          ? "Current webhook URL found in Plex."
          : "Current webhook URL was not found. Add it in Plex settings.",
        check.outdated ? "Remove older Plex Watch Sync URLs from Plex." : "",
      ]
        .filter(Boolean)
        .join(" "),
    );
  }),
);
bind("#refresh-inbound", () =>
  report("#inbound-refresh-status", async () => {
    applyConfig(await requestPlugin("/config"));
    await loadIncoming();
    setNotice("#inbound-refresh-status", "Playback result refreshed.");
  }),
);
bind("#refresh-incoming-directory", () =>
  report("#incoming-status", async () => {
    await load();
    setNotice("#incoming-status", "Plex accounts and Silo profiles refreshed. Your draft is kept.");
  }),
);
bind("#verify-silo", () => report("#connection-silo-status", loadSiloUsersWithAPIKey));

async function loadDashboard(): Promise<void> {
  $("#retry-load").hidden = true;
  $("#next-step").textContent = "Loading plugin settings…";
  try {
    await load();
  } catch (error) {
    $("#overview-setup").hidden = false;
    $("#retry-load").hidden = false;
    throw error;
  }
}

bind("#retry-load", () => report("#next-step", loadDashboard));
setTab(location.hash.slice(1), false);
report("#next-step", loadDashboard);
