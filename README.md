# Binjy

Browse, search and play Plex, Jellyfin, Emby and Silo in one place, and watch in sync with friends. Make an account at
[app.metadb.net](https://app.metadb.net) and connect your own servers.

Go serves the site, talks to your media servers and carries the video. The pages are TypeScript. Accounts are handled by
[Better Auth](https://better-auth.com), a small Node service that the Go program starts and stops itself.

## Run the site

Point `app.metadb.net` at a Debian or Ubuntu server with Docker, then run this there:

```sh
curl -fsSL https://raw.githubusercontent.com/Jakethesnkae/Binjy/main/install.sh | sudo bash
```

It builds Binjy, keeps everything in `/home/Binjy`, and puts nginx with https in front. On a server that runs MetaDB, it uses MetaDB's nginx
instead of a second one, and leaves MetaDB's own settings alone. Certbot accepts the terms of Let's Encrypt for you.

Open `https://app.metadb.net` right away and create the owner account: a new Binjy belongs to whoever opens it first. After an hour without an
owner it locks until `sudo docker restart binjy`.

To update, run it again. For another address, put it in front of `bash`: `sudo BINJY_SITE=watch.example.com bash`.

Everything else is on the page:

- **Settings, Media servers:** Plex, Jellyfin, Emby or Silo. Plex is approved on Plex's own site. The others take a normal
  username and password, used once and not kept. For Silo, use the port it offers to Jellyfin apps (8096 by default).
- **Admin:** how busy Binjy is, and *Anyone can create an account*, which is on at first. When it's off, people need an invite.
- **Admin, People:** invites that work once for 7 days, password reset links, removing people, and who else is an admin.
- **Admin, This Binjy:** the main address, Google sign-in and email, only for the owner.

`/home/Binjy` holds the accounts, server sign-ins and the key that locks them. Back it up, and keep the backup private.

Each person also has their own theme, starting page, playback quality, languages, shortcuts and library order under Settings, saved to their account.
They can be exported to a file and imported again. Settings, About shows the version and, for the owner, whether GitHub has a newer one.

### Who sees what

Everyone can connect their own servers, which stay private to them. The owner can share a server with chosen people, or with
everyone when sign-ups are off, and those people then watch as the owner on it: same libraries, same progress. For separate progress, each person adds the
server with their own login.

Everyone else can only add servers on the public internet. When sign-ups are off, they can also add ones at an address the owner has already added.

### If you can't sign in

Check that `PUBLIC_URL` (`sudo docker inspect binjy`) is exactly the address you open. It overrides the saved main address. Forgotten owner password: use **Forgot your password?**, then find the link in `docker logs binjy` if email isn't set up.

`TRUST_PROXY=1` counts sign-in attempts per visitor, from the `X-Forwarded-For` that nginx sets. Leave it out if nothing is in front of Binjy.
`PORT` and `DATA_DIR` can also be changed.

## Where to run it

Binjy handles sign-in, browsing and rooms. Video goes straight from your media server to the viewer, or through Binjy where that can't be done:

| Who is watching | Where the video comes from |
|---|---|
| Someone who connected the media server with their own login | Straight from it, if it has a public address (`https`, when Binjy has that too) |
| The same person, but their browser can't reach the server | Through Binjy, by itself |
| Someone in a watch-together room who has their own login to that server | Straight from it too. The room only carries the remote |
| Someone a server is shared with, or a room guest without a login of their own | Through Binjy, because going straight there would hand them the owner's login |
| Any server on a private network | Through Binjy, which then runs on that network too |

So with a public Plex, Jellyfin, Emby or Silo, Binjy can run on a small host elsewhere, and friends who connect with their own logins cost it no video
traffic, in rooms too. Shared servers and guests without a login do. The player says "direct" next to the time when Binjy isn't in between. Text subtitles inside an MKV are read along with the film. Other text subtitles come through Binjy.

## The Android app

The [app for phones and TVs](https://github.com/Jakethesnkae/Binjy-android) plays originals with Google's ExoPlayer, on the device's own video chip. What that can't play, such as DTS sound on most
phones, the page plays as in a browser.

## The Windows app

The [desktop app](https://github.com/Jakethesnkae/binjy-desktop) plays films on Windows with [mpv](https://mpv.io) instead of the browser: the file goes to it untouched, with
4K HEVC, HDR, Dolby Vision (sent as HDR10) and every soundtrack and subtitle in it. Its
picture, sound and subtitle settings are under *Settings, Video playback*, and stay on that computer. The app updates itself; *Settings* shows its version and a button to do it right away.

## Your other screens

Open Binjy on another screen with the same account, and **Devices** appears in the player. It starts what you're watching there at the same
spot: TVs and computers start by themselves, phones and tablets ask first. Several screens can play at once, saved as a group if you like, and play,
pause and skipping reach all of them. While something plays elsewhere, a bar at the bottom opens **Binjy Control**, a remote with position,
volume, speed, quality, audio and subtitles. A screen has to have Binjy open to be listed. Its name is under Settings, General.

## Home page

Plex servers show the same rows as Plex's own home page, including collections you pinned there. Jellyfin, Emby and Silo show
continue watching and recently added for each library.

## Playback

Binjy asks each browser what it can play, then picks the quickest way that works:

1. **Original:** the file is sent as it is. This includes MKV in browsers that open it, such as current Chrome.
2. **Copied:** the server copies the video and only repackages it, or changes the sound.
3. **Converted:** the server re-encodes the video. This is the slow one, and only a last resort.

The player shows which one it used and how long it took to start, next to the time. If a quick way fails on some device,
the player switches to a converted version by itself.

Text subtitles (SRT, ASS, WebVTT) are drawn by the browser over the video, with the styling, positions and fonts from the file, so they don't
force a conversion. For a Plex file with built-in subtitles, Binjy reads through the file once to collect them. That is quick
when it runs on the same network as Plex, and lines appear as they are found. Picture subtitles (PGS, VobSub) still have to be converted into the video,
as do all subtitles on iPhones.

Under Settings, a quality below Original limits the data used, which usually means converting. On Plex, choosing another
soundtrack, or subtitles that get converted, also changes the remembered choice on that Plex account. Titles resume where the server
left off, but watching here doesn't yet update your place on the server.

## On Android and Android TV

The app is in [Binjy for Android](https://github.com/Jakethesnkae/Binjy-android). It shows these same pages full screen, and on a TV the arrows of the
remote move around in them (`ui/remote.ts`).

## Watching

- **Your place is kept on the media server**, so Continue Watching there and in its other apps goes on from where you stopped. Only for people who
  connected with their own login: what a guest watches never changes the owner's list.
- **Quick starts:** Dolby, DTS and TrueHD sound, second soundtracks, and MKV files a browser can't open are read by the page itself (`ui/engine.ts`),
  so the media server has nothing to convert. If a device can't do it, the media server converts as before. Pictures a device can't show and
  picture-based subtitles are always converted.
- **Next episode:** starts by itself after 10 seconds, unless you press **Stay here**.
- **Skipping:** tap twice on the left or right side, or use the arrow keys.
- **Your own keys:** Settings, Player controls. The performance overlay (`i`) shows frames, what's loaded and where the video comes from.

## Watch together

Open a title, press **Watch together**, then **Invite**. Anyone with the link can join without an account and only sees what the room is watching.

- **Lobby:** everyone gathers and says when they're ready. The host starts, or picks something else without needing a new link.
- **Same moment:** the video starts once everyone has it loaded, and skipping waits for everyone again. If someone's connection runs dry, the room pauses
  for them, for at most 10 seconds, and not again within 30.
- **The remote:** everyone can play, pause and skip, unless the host turns that off.
- **Next episode:** when an episode ends, the next one starts by itself after 10 seconds, as long as the host is there. The host can press **Stay here**.

Rooms end 12 hours after the last person leaves, or when Binjy restarts.

## Security

- Use HTTPS for anything beyond your home network. Sign-in and video are readable on plain HTTP.
- Server sign-ins, the Google secret and the mail password are encrypted in the database. The key sits next to it in `/data`, so
  whoever controls this machine can still read them.
- For video that comes straight from a media server, a person's own login to that server is sent to their own browser, as those servers' own websites do.
  Nobody else's ever is.
- While anyone can create an account, strangers' video can pass through this server too, for media servers their browser can't reach directly.
- The owner is the first account. They can make others admins, who can invite, remove and reset members, and open or close sign-ups. Admins can't
  change the owner or each other, share the owner's servers, or see the mail and Google settings.

## Test

```sh
npm ci --prefix ui && npm run build --prefix ui   # the pages are TypeScript in ui/, compiled into web/
npm test --prefix ui
go test ./...
cd auth && npm ci && npm test
```

Includes [hls.js](https://github.com/video-dev/hls.js) 1.7.5, Apache-2.0 (`web/lib/hls.LICENSE`).
Includes the [Host Grotesk](https://github.com/Element-Type/HostGrotesk) typeface, SIL Open Font License (`web/font.LICENSE`).
Uses [Mediabunny](https://github.com/Vanilagy/mediabunny) 1.66.8 (MPL-2.0) and its sound extensions, which contain parts of FFmpeg (LGPL-2.1-or-later).
They are bundled from the published npm packages when the pages are built.

Includes [JASSUB](https://github.com/ThaUnknown/jassub) 2.5.39, which draws subtitles with libass. It is bundled from the published npm package with
esbuild, and its parts are under several licenses, including LGPL-2.1-or-later. Its files in `web/lib/jassub-2.5.39` can be replaced with your own build.
