# Prepare the publication trial repository migration

The frozen source is commit `8d703524bbf2cb4491aca7dfeca7b351af710732`. The separate Go module has six tracked files, including its embedded static assets. Choose an approved destination with the service owner before publishing anything. Keep the current source and running service available through destination verification.

Generate a replayable mbox privately from the pinned commit. The mbox preserves the path changes, commit author and message. Use the subtree split for the destination's Git history.

```sh
base=8d703524bbf2cb4491aca7dfeca7b351af710732
prefix=web/publish-trial
git format-patch --stdout --full-index --binary --root --relative="$prefix" \
  "$base" -- "$prefix" > publication-trial-history.mbox
split=$(git subtree split --prefix="$prefix" "$base")
test "$(git rev-parse "$split^{tree}")" = "$(git rev-parse "$base:$prefix")"
git log --oneline "$split"
```

On the controller, clone the approved empty destination into a separate location. Transfer the split commit there from the source repository and retain it as the destination's initial history. Change the hard-coded origin to a required deployment setting in a follow-up commit and test the configured origin with the existing browser and server routes. Build the module from the destination checkout and recover the exact split commit from the destination before changing the source tree.

Record the installed service's executable identity, readiness, start timestamp and state location before and after the migration. Keep the existing executable, configuration and state in place during repository verification. Any deployment or executable replacement requires a separately coordinated service change.

After the owner verifies destination history, build and service continuity, remove the original module and this migration note in the same change. Add a staged source guard for the former private domain with escaped dots or character classes so the guard itself does not contain the literal hostname. Verify no remaining references, tracked artifacts, or Workbench build changes.
