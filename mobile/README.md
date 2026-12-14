# Tentaicle for Android and iOS

For Android, download `tentaicle-android.apk` from the
[GitHub release](https://github.com/thepaulm/tentaicle/releases) and verify it
against `SHA256SUMS` before sideloading.

Use Flutter 3.50 or later, the Android SDK for Android, and Xcode on macOS
for iOS. Use a Google-authenticated Tentaicle registry with a publicly trusted
HTTPS certificate. The registry administrator must allow your Google account,
and the machine must run an enrolled Tentaicle agent.

From this directory:

```sh
flutter pub get
flutter run
```

Pass `--dart-define=TENTAICLE_REGISTRY=https://registry.example.com` to
`flutter run` to prefill the registry URL. For a physical iPhone, select your
development team in the Runner target in Xcode.

1. Enter the registry URL and tap **Sign in with Google**, then **Copy code and
   open browser**. Paste the code on the approval page and approve the mobile
   device. Return to the app to finish signing in.
2. Select an online machine and an existing session. Use **Take over** if the
   session is already attached. Confirming disconnects the other client and
   keeps the session running. **New session** starts a shell on the selected
   machine.
3. Tap the console or keyboard icon to type directly. For autocorrect, tap
   **Compose**, write your text, then tap **Send** to insert it and press
   Enter in one action. The toolbar also includes Ctrl+C,
   Escape, Tab, and arrow keys.
4. Swipe down over the output to see earlier messages, or swipe up to return
   to newer ones. Full-screen apps that do not request mouse scrolling receive
   one Page Up or Page Down per swipe. Use the toolbar arrows for prompt history.
5. Tap **×** in the console to detach and return to sessions. The remote shell
   keeps running. Tap **×** in sessions to return to machines. **Log out**
   revokes the mobile device credential and removes it from the local store.

If the network drops, return to the session list and select the session again.
The app uses the registry's ICE servers, including TURN when configured.

```sh
flutter analyze
flutter test
flutter build apk --debug
flutter build ios --simulator
```

## Release APKs

Build and sign the Android APK from the commit being tagged. Keep the signing
key on the build machine. Before pushing the version tag, publish the APK on a
separate `release-assets/<tag>` ref. Its tree should contain
`tentaicle-android.apk` and a `SOURCE_COMMIT` file with the full source commit
hash. The tag workflow validates the source hash and adds the APK to the release
and its checksums. Remove the staging ref after publication.
