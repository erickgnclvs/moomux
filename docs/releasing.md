# Releasing

Every merge to `main` ships. There is no manual release step in the normal flow.

```
merge to main → Test workflow → Deploy workflow → tag vX.Y.Z → Release workflow
                                                          (goreleaser, Homebrew tap)
```

1. `Test` runs on the merge commit.
2. When `Test` finishes green, `Deploy` runs `scripts/next_version.sh`, pushes
   the tag, and dispatches `Release` for it. The dispatch is explicit because a
   tag pushed with the default `GITHUB_TOKEN` does not start other workflows.
3. `Release` builds, signs and publishes with GoReleaser. After attestation,
   `scripts/homebrew_formula.py` fills in `packaging/moomux.rb.tmpl` with the
   tag and four archive hashes from `dist/checksums.txt`. The workflow updates
   `Formula/moomux.rb` in `erickgnclvs/homebrew-moomux` with the tap token.

We keep a formula because `brew services` uses its service definition and
the built-in updater recognizes installs in the Homebrew Cellar. To check
the release config and formula locally, run `goreleaser check` and
`bash scripts/homebrew_formula_test.sh`.

## Version rules

`next_version.sh` reads commit subjects since the last `vX.Y.Z` tag.

| Commit | Bump |
|---|---|
| `type!:` subject, or a `BREAKING CHANGE` footer | major |
| anything else (`feat:`, `fix:`, `chore:`, …) | patch |

It prints nothing, and Deploy does nothing, when HEAD is already tagged.

## Cut a minor release by hand

Minor bumps are never inferred. Tag the commit yourself:

```bash
git fetch origin
git tag -a v0.7.0 -m v0.7.0 origin/main
git push origin v0.7.0
```

The tag push starts `Release` through its `push: tags` trigger.

## Re-run a release that failed

A failed `Release` leaves the tag in place. If the tag has no GitHub release,
re-running `Deploy` for that commit dispatches `Release` again. If the release
already exists and the tap update failed, re-run the failed `Release` job.
This keeps the workflow and packaging scripts from the same revision.

To dispatch the current workflow for a tag that includes the formula generator:

```bash
gh workflow run release.yml --ref main -f tag=vX.Y.Z
```

The input must be an exact `vX.Y.Z`. Check the result with:

```bash
gh run list --workflow release.yml --limit 3
```

After a release, confirm the commit reached `main`:

```bash
git fetch -q origin && git merge-base --is-ancestor <sha> origin/main \
  && echo "in main" || echo "NOT in main"
```

## Rotate a secret

`Release` uses three repository secrets:

| Secret | Used for |
|---|---|
| `MACOS_SIGN_P12` | The macOS signing certificate, base64 encoded |
| `MACOS_SIGN_P12_PASSWORD` | Its password |
| `HOMEBREW_TAP_TOKEN` | A token that can push to the `homebrew-moomux` tap repository |

Set the new value, then re-run a release to test it:

```bash
gh secret set HOMEBREW_TAP_TOKEN
gh secret set MACOS_SIGN_P12 < cert.p12.b64
gh secret set MACOS_SIGN_P12_PASSWORD
```

Keep the same signing certificate across releases when you can. The macOS
permission grants described in the README survive upgrades only while the
signature stays the same.

## Validate the macOS CLI icon

The manual `macos-cli-icon.yml` workflow builds an Apple Silicon `.app` around
the Go CLI and signs it with the existing CLI release certificate. The icon
comes from `packaging/macos-cli/icon.icns`. The release workflow uses
the same packaging script for both macOS architectures. Homebrew links
`moomux` to the executable inside the bundle. The macOS tarballs also retain
the standalone `moomux` for direct downloads. Running the manual workflow
doesn't publish a release or change Homebrew.

On the test Mac, generate a throwaway `age` identity. Pass only its public
recipient to GitHub; this keeps the contents of the Actions artifact private
even though the repository is public.

```bash
mkdir -p .build
go run filippo.io/age/cmd/age-keygen@v1.3.1 -o .build/cli-icon.agekey
recipient="$(go run filippo.io/age/cmd/age-keygen@v1.3.1 -y .build/cli-icon.agekey)"
gh workflow run macos-cli-icon.yml --ref main -f recipient="$recipient"
```

Once the run succeeds, download its `moomux-cli-icon` artifact and decrypt it:

```bash
gh run download RUN_ID -n moomux-cli-icon -D .build/cli-icon-check
cd .build/cli-icon-check
go run filippo.io/age/cmd/age@v1.3.1 --decrypt -i ../cli-icon.agekey \
  -o moomux-cli-icon.tar.gz moomux-cli-icon.tar.gz.age
tar -xzf moomux-cli-icon.tar.gz
codesign --verify --strict 'Moomux CLI.app'
ln -s 'Moomux CLI.app/Contents/MacOS/moomux' moomux
./moomux --version
```

The workflow checks the bundle against the standalone CLI's release signing
requirement. Use the temporary symlink on the test Mac to re-run an operation
that previously used an existing CLI permission grant and check whether macOS
asks again. Also check the icon on a fresh **Privacy & Security → App
Management** entry attributed to the bundled CLI, using a disposable app as
the update target. Finder's icon and a passing signature check don't verify
either of those behaviors.
