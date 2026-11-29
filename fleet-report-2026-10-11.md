# Fleet throughput report — 11 October 2026, 21:20

## Summary

- **All 38 servers are up**, and all of them have the current scene.
- Together they send **9.92 million pings per second** (one ping = one pixel).
- The scene is now **420,549 pixels**, so each pixel is redrawn about **24 times per second**. When someone paints over one of our pixels, we usually overwrite it again within about 40 ms.

## How it was measured

For 3 minutes, every 10 seconds, I read the live send rate (packets per second) that each server reports about itself. That gives 18 readings per server, and every number below is the average of them.

## Results

| | Value |
|---|---|
| Total send rate | 9.92M pps (lowest reading 9.74M, highest 10.11M) |
| Pixels in the scene | 420,549 |
| Redraws per pixel | ~23.6 per second |
| Fast servers (34) | 274k pps on average, from 207k to 324k |
| Slow servers (4) | 147k pps on average: `pings` 157k, `pings4` 153k, `pings14` 140k, `pings16` 137k |

### Fast and slow servers

All servers are the same type of Hetzner VM, but they land on different physical machines. VMs on machines with a 2.2–2.3 GHz CPU send roughly **twice as much** as VMs on 2.4 GHz machines. The limit is in Hetzner's network layer, not in our software. Our VMs aren't busy, and the CPU in each VM is about half idle. Which machine a VM lands on is luck, so the only fix is to delete the VM and create it again until it lands on a fast machine.

### Bigger scene, fewer redraws

The total send rate stays almost the same whatever we draw. The scene size decides how often each pixel is refreshed:

| Time | Pixels in scene | Total pps | Redraws per pixel per second |
|---|---|---|---|
| 16:58 | 277k | 10.11M | 36.5 |
| 18:22 | 347k | 9.95M | 28.7 |
| 21:20 | 421k | 9.92M | 23.6 |

The total did slip slightly, by 2%. With more distinct pixels, each server sends to more different addresses, and Hetzner's network handles that a bit less efficiently. The slow servers notice this most: `pings14` and `pings16` dropped from about 156k to about 138k pps today.

## What could improve it

1. **Re-create the 4 slow servers** until they land on fast machines. Each one that does adds about 130k pps, so roughly +0.5M pps if all four succeed. Note that `pings` is also the SSH jump host, and re-creating it changes its IPv4 address.
2. **Run `./pingctl balance`.** It gives faster servers a bigger share of the pixels. The current split was set for a smaller scene, so it is a bit out of date.
3. **Keep the scene smaller** if fast redraws matter more than covering a bigger area.

<details>
<summary>Per-server averages</summary>

| Server | pps | Pixels |
|---|---|---|
| pings24 | 323,900 | 13,760 |
| pings5 | 315,063 | 13,163 |
| pings25 | 310,032 | 12,401 |
| pings34 | 309,920 | 12,764 |
| pings32 | 303,588 | 12,206 |
| pings23 | 302,451 | 13,353 |
| pings2 | 301,542 | 12,163 |
| pings21 | 301,053 | 13,128 |
| pings36 | 300,626 | 13,765 |
| pings29 | 299,402 | 11,099 |
| pings39 | 297,524 | 11,689 |
| pings27 | 293,337 | 12,487 |
| pings38 | 288,532 | 11,956 |
| pings28 | 287,106 | 11,313 |
| pings7 | 284,009 | 11,190 |
| pings26 | 279,393 | 12,891 |
| pings37 | 279,283 | 12,275 |
| pings20 | 278,454 | 13,510 |
| pings19 | 277,855 | 11,595 |
| pings13 | 277,085 | 10,967 |
| pings17 | 276,530 | 12,365 |
| pings11 | 274,882 | 12,402 |
| pings40 | 274,652 | 11,449 |
| pings12 | 256,157 | 10,601 |
| pings3 | 252,943 | 10,413 |
| pings35 | 250,896 | 10,348 |
| pings8 | 248,655 | 9,656 |
| pings15 | 234,830 | 10,308 |
| pings6 | 232,330 | 9,912 |
| pings18 | 230,039 | 10,033 |
| pings9 | 229,807 | 9,611 |
| pings33 | 226,084 | 9,864 |
| pings31 | 224,348 | 9,769 |
| pings22 | 206,874 | 9,411 |
| pings (slow) | 156,996 | 6,913 |
| pings4 (slow) | 152,846 | 6,147 |
| pings14 (slow) | 139,568 | 6,799 |
| pings16 (slow) | 137,408 | 6,873 |

</details>
