import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { runInNewContext } from "node:vm";

test("activity distinguishes a delivered webhook from an imported play with an unverified date", () => {
  const bundle = readFileSync(new URL("./admin.js", import.meta.url), "utf8");
  const classifiers = bundle.match(/^function activityType\([\s\S]*?^}\nfunction activityResult\([\s\S]*?^}/m);
  assert.ok(classifiers, "expected the bundled activity classifiers");
  const classify = runInNewContext(classifiers[0] + "\nactivityResult;") as (row: object) => string;

  assert.equal(classify({ event_type: "plex_webhook", code: "received" }), "Received");
  assert.equal(classify({ event_type: "plex_webhook", code: "no_match" }), "Skipped");
  assert.equal(
    classify({ event_type: "plex_webhook", direction: "Plex → Silo", code: "progress_written" }),
    "Accepted by Silo",
  );
  assert.equal(classify({ event_type: "history_import", status: "accepted" }), "Needs verification");
  assert.equal(classify({ event_type: "history_import", status: "imported" }), "Confirmed");
  assert.equal(classify({ event_type: "Resume conflict", code: "skipped" }), "Conflict");
  assert.equal(classify({ event_type: "Plex reconcile", code: "unwatched_written" }), "Confirmed");
  assert.equal(
    classify({ event_type: "Resume correction", result: "needs verification", code: "received" }),
    "Needs verification",
  );
});
