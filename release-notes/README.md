# Release notes

Before tagging a release, add its notes here, in a folder named for the
version:

```
release-notes/1.1.8/ios.txt      → TestFlight's "What to Test" (4000 characters at most)
release-notes/1.1.8/android.txt  → Play's "What's new" (500 characters at most)
```

- The release workflows read only the folder for the version being tagged
  (`ios/v1.1.8` reads `release-notes/1.1.8/ios.txt`), so last release's notes
  can't go out by mistake.
- Without a file, the release goes out without notes (a warning says so), to
  add by hand.
- Android notes over 500 characters stop the release before it builds.
- The notes are only filled in. Sending the build to testers stays by hand:
  roll out the Play draft, and add the TestFlight build to the external
  group, once you've tried it.
