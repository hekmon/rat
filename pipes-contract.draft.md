# What a portal promises (draft)

Draft of 2026-11-24, from the design settled that day, every line of it agreed, written before
the code, which is checked against it. The portals with a remote pipe exist since 2026-11-25
(`remote_pipe`); of those with a local pipe (`local_pipe`), a download of a remote file into a
local pipe, and an upload from a local pipe into a remote file or into a remote pipe, exist since
2026-12-01, and a download from a remote pipe into a local pipe since 2026-12-02: all four
combinations exist. Its final place is `cmd/ratd/README.md`, next to "What a transfer promises".

A portal is a transfer with a pipe at one end, or at both, where a file transfer has files. It is
asked with `local_pipe` and `remote_pipe` on `upload_file` and `download_file`, each end being a
file or a pipe on its own: a local file into a remote pipe, a remote pipe into a local file, a
pipe into a pipe. *The command* at a pipe is the agent's: one writing, at a source pipe; one
reading, at a destination pipe. rat and ratd never start one, and never stop one.

The model is a portal: it opens, both sides making their pipe; the tool answers ready; commands
use it; it closes, both sides packing up. The code sticks to it, and to nothing else.

As for a transfer, the list below is what a review checks the code against. A finding is a bug
when it breaks a guarantee, reproduced on a local file system on Linux or macOS; otherwise it is a
limit, a line below and no code, or nothing. A fix adds no promise.

**Where two events meet.** A portal has instants where two events meet and nothing orders them: a
command opening or leaving a pipe as its portal closes or is cut, a close or a stop arriving as a
request returns, a stream ending as its link is cut. Each side then acts on what it saw first.
Such an instant lasts a few system calls on the side acting, and up to a few hundred microseconds
for a command meeting it (600 µs measured on macOS, where the open of a pipe is slow): a finding
is in one when it is reproduced only by timing one event against the other, and no longer with
the two a second apart. Inside it, three things
hold, and a finding is a bug only when it breaks one of them:

- **nothing told whole that is not**: Done is told of a stream delivered whole and of no other
  (P3), and a destination file is whole or untouched (P7);
- **nothing left** by rat nor ratd: no pipe, no temporary file, no end left open (P10);
- **nothing waits past its bound**: a tool call 50 seconds, a stop of rat or of ratd 10 seconds,
  the grace ratd gives its calls in flight.

The rest holds outside it: what an answer tells of a command (P11), which of two outcomes is told,
a stop delayed by nothing (P12). Inside, an answer may tell the instant before or the one after,
and a command may be given what either gives. Such a finding is a limit, its line below (Q16 and
Q23 are of that kind), and no code.

**Guarantees.**

- **P1. The pipes are the portal's.** A portal makes its pipes, at the paths named: rat the local
  one, within its transfers directory, ratd the remote one. Where anything is, it refuses, and
  touches nothing. The directory of a pipe must exist, none being made for one, and the options of
  a file (`overwrite`, `in_place`) are refused where they would apply to a pipe.
- **P2. Ready is told from the fact.** "Ready" is answered once every pipe exists, every file end
  was checked as a transfer checks it before its first byte (L9), and ratd answered that its side
  is ready. Nothing has flowed, and the call returns then, without waiting for a command. An
  opening that fails leaves nothing on either side.
- **P3. One stream, as given.** A portal carries one stream. What reaches its destination is what
  its source gave, in order, nothing added: all of it when told done, its beginning otherwise.
- **P4. It closes by itself when its source ended.** A source file sent whole, or a source pipe
  whose command closed its end: the rest is delivered, a command reading sees the end of its
  input, a destination file is put in place, and both sides delete their pipes.
- **P5. A cut is never an end for a command reading.** When the link is lost, or the source fails
  (a file that changed, a read failing), the side of a destination pipe keeps its end open: its
  command sees no end, and waits, until the portal is closed.
- **P6. A command writing is told by the system.** At a cut and at a close, the side of a source
  pipe closes its end: the command gets a broken pipe.
- **P7. A file end is a file.** A destination file is whole or untouched (G3), written in place
  when asked (G7), replaced only with `overwrite` (G4), with its nine bits (G6): the file end keeps
  every option it has today. A new file made from a pipe takes the bits of that source as from any
  other, those of the pipe, 0600, minus the umask.
- **P8. A close packs up.** `cancel` closes the portal of its paths: each side closes its end and
  deletes its pipe. The paths alone name it: it works after a cut and, for a portal ratd holds (a
  remote pipe), from a rat started again and from another rat of the session (a cut rat has not
  told yet: Q20; a local pipe another rat holds: Q21). A portal whose only pipe is local is its
  rat's alone, ratd holding a transfer of a file and no portal: no other rat closes it, and a rat
  started again finds none (the pipe a killed rat leaves: Q9). A portal broken is known by its
  paths until closed, and opening another there is refused meanwhile.
- **P9. The names go first.** At a close, and at a cut as it sees it (Q15, Q22), each side deletes
  its pipe at once (a download its client does not take: Q24), whatever becomes of a command
  still at it: a command arriving later is told there is no such file, rather than left waiting
  at a pipe nobody serves.
- **P10. Nothing left.** Once a portal closed, by itself or asked, and after a clean stop of rat
  or of ratd: no pipe, no temporary file, no end left open.
- **P11. Each command is accounted for.** An answer about a portal that ended tells, for each
  pipe, what its command saw: the end of its input once all of it came; the end of its input
  after N bytes of a stream that was not whole; a broken pipe; or that it still waits.
- **P12. Nothing waits on a portal.** A tool call waits 50 seconds at most, the same paths again
  following the portal, and stopping rat or ratd is never delayed by one (G8). The outcome of a
  transfer rat runs is kept until told (Q18 for a close it runs none for). No byte reaches the
  model (G9).

**Outcomes.** Every answer about a portal conveys one of these states, the opening cut of Q17
aside, which tells that ratd's side is not known.

| State | When | What the agent does |
|---|---|---|
| Ready | it opened | starts its commands, calls again with the same paths |
| Done | its source ended and all of it was delivered | reads the exit statuses of its commands |
| Stopped | the command reading left before the end of the source; the command writing got a broken pipe | reads why in its terminal |
| Cut, nothing held | the link lost or the source failing, the destination a file: the file untouched, a command still writing got a broken pipe. A command that had closed its end, all it wrote taken, saw nothing of what failed after it: ratd failing to write the file, untouched, or its answer lost, the file then written or not, as for a file upload | fixes the cause, opens again; the answer lost, checks the file first |
| Broken | the same, the destination a pipe: its command waits | stops that command in its terminal, then calls with `cancel` |
| Closed | `cancel` was asked | stops a command still reading, and does not trust what it made of a stream that was not whole |
| Refused | it could not open | fixes the cause; nothing was left |

**Limits.** Each is a line a finding is closed with.

- **Q1. The line in the sand.** The system gives a command reading a pipe two things: more data,
  or the end. There is no error to hand it, and deleting its pipe tells it nothing. So rat and
  ratd say what each command saw, and the agent acts in its terminal: they do not handle what
  they can not.
- **Q2. A close asked ends a command reading.** Closing its end is what tells it the data ended,
  on a stream that was not whole. The answer says so, and the description tells to stop that
  command first, then close.
- **Q3. A source pipe ends when its command closes it.** A command that failed closes it too:
  Done then delivered, and put in place, what it wrote. Its exit status tells whether that was
  all, and the answer says so.
- **Q4. Done is delivered, not used.** The stream reached the pipe and its end was closed: what
  the command made of it is its own, told by its exit status.
- **Q5. rat stopping closes its side.** A local command reading then takes what it got for the
  whole, and nobody tells it otherwise. ratd stops its terminals before its pipes, so its side
  has no such case, but for a command arriving as ratd stops (Q23).
- **Q6. A portal nobody closes** stays: one ready and unused, or one broken, until ratd stops. rat
  stopping ends one case only, a download ready and unused, which ratd sees leave: an upload no
  command reads is not seen (Q15), and a broken portal stays whoever leaves. No time limit.
- **Q7. Other commands at a pipe.** Two commands opening one pipe share its stream between them,
  and a command that is not the agent's may open it. Not prevented. A second command reading a
  pipe a portal reads may also be given, as the portal closes, bytes that are not of the stream:
  what the portal writes to leave its own read, until it left. On macOS the end of a stream
  reaches only some of several commands waiting in a read of one pipe (measured: 2 of 4, all of
  them on Linux), the end of the portal being one of them.
- **Q8. No size, no check.** A source pipe has no size: progress tells bytes, no total and no time
  left, and the change check of a source file (G1) has no meaning for it.
- **Q9. Killed.** A rat or a ratd killed leaves its pipes behind (L3). One left at a path is
  refused there as anything else is (P1), and removed by hand: neither deletes a pipe it did not
  make.
- **Q10. Windows** (rat only): no local pipe. `local_pipe` is refused there, `remote_pipe` works.
- **Q11. File systems without pipes** (FAT, some network ones) refuse a portal, as the system
  tells it.
- **Q12. The limits of a transfer hold** for a file end, and for the link: L1 to L16.
- **Q13. Nothing between rat and ratd.** A portal's upload is answered before its body is sent
  (see The link). A proxy between the two may hold that answer until the body ended, and "ready"
  with it: a portal is promised on a direct connection, which mutual TLS makes the usual one.
- **Q14. A local pipe is where its path says.** rat makes it at the path given, under its
  transfers directory, and tells the agent its full path. Every path rat writes begins with that
  directory, and that is all it promises there: a symbolic link among the directories of the path
  is followed as the system follows it, and is the business of whoever put it there.
- **Q15. An upload's cut is seen once a command reads.** ratd reads the body of an upload only
  when a command opened its pipe, and the system tells it nothing of a client gone behind data it
  has not read. Until then the pipe stays, and a command arriving is given what ratd received: all
  of a file received whole, with its end; otherwise its beginning, then nothing, the portal
  broken. `cancel` closes it, and opening another there is refused meanwhile.
- **Q16. A pipe someone else removed.** A portal waits in the open of its pipe, which only the
  name of the pipe lets it leave. That name removed by someone else (`rm` in a terminal), `cancel`
  frees the path and answers all the same, and ratd is left one thread waiting in that open until
  it stops. Removed once a command opened the pipe, ratd is left waiting for that command instead:
  one writing is told at its second write, not its next, and one that writes no more holds a
  thread of ratd as long as it lives. A pipe removed in the instant between its portal told ready
  and its side reaching the open of its end, rat's or ratd's, is not waited in: that open finds
  no pipe, and the portal ends by itself, an error telling the pipe missing, its path freed,
  rather than at a `cancel` (the same on Linux and macOS, both ways; a `rm` typed in a shell does
  not hit that instant).
- **Q17. An opening that is not answered.** `cancel` waits for a portal still opening, ratd knowing
  it by its path only once it made it. Not answered within 50 seconds of the cancel, the opening
  is cut on rat's side and told so: whether it reached ratd is not known, and the same `cancel`
  again asks ratd.
- **Q18. A close rat has no transfer for.** A `cancel` finding no transfer in rat (rat restarted,
  a cut already told) is one request to ratd, and its answer is its telling: rat has nothing to
  keep it in. The answer lost, the harness giving up on the call, what the command at the pipe
  saw is told to nobody, and the same `cancel` again tells nothing is open there, which is true.
- **Q19. Ready and a cancel crossing.** A call made once a `cancel` was asked is not told ready.
  A call already waiting for the opening when the `cancel` comes may be: the portal did open,
  and the `cancel` then tells it closed. Both answers are true, in that order; the agent, which
  asked the `cancel`, knows which stands.
- **Q20. A cancel finding a cut not told yet.** rat tells an outcome before anything else: a
  `cancel` coming after a cut no call has told yet tells the cut, and that the portal is not
  closed on ratd's side; the same `cancel` again closes it (Q18).
- **Q21. A close asked by another rat.** The rat holding a local pipe is told by ratd that the
  portal ended, not who asked: it keeps a command reading waiting, as at a cut (P5), tells what
  ratd said, or a cut when the close cut a write under way (Q24), and its own `cancel` closes its
  side.
- **Q22. A download's cut is seen once a command reads.** rat reads a download into a local pipe
  only when a command opened that pipe, and the system tells it nothing of a ratd gone meanwhile.
  Until then the pipe stays and the portal is told ready; a command arriving is given what rat's
  connection held: all of a stream received whole, with its end; otherwise its beginning, then
  nothing, the portal broken. `cancel` closes it. A `cancel` before any command read the local
  pipe drops what rat's connection held, a stream written whole included: the command that wrote
  it saw nothing wrong, and the answer tells ratd's portal gone, not what was dropped. P11 does
  not reach that command.
- **Q23. A command arriving as a portal closes.** A close deletes the name of its pipe: a command
  opening it at that instant finds no pipe, or is let in and given what a close gives any command
  (P6, Q2). On macOS a third outcome exists: its open found the name just before it was deleted,
  then waits for an other end that is closed already, at a pipe nothing can name any more, the
  answer telling that no command had opened it. The system does that, between finding the name
  and waiting at the pipe, and nothing a portal does reaches that command: it is stopped in its
  shell or its terminal. Measured on a local pipe of rat, for an open issued 100 to 400 µs after
  the `cancel`; not seen on Linux in 1,700 tries. A close looks at the pipe for a command its side
  never saw: a command reading the pipe that arrives between that look and the deletion of the
  name is given the end of its input, and told as none. A command that opened the pipe for
  writing and left without writing leaves nothing to find: told as none too. One that wrote and
  left in that instant is found by its bytes, none of them taken, and told as one still writing: a
  broken pipe at its next write, after 0 B read from it. It has no next write and saw nothing
  wrong: the 0 B is its account. A stop of ratd looks for a command the same way: a command
  reading that arrives between that look and the deletion of the name is given the end of its
  input after 0 B before its terminal stops, the portal not held (Q5), or, on macOS, waits in its
  open as at a close, until its terminal stops (measured on 2026-12-04: 58 stops of 150 on macOS
  for an open issued within 600 µs of the stop, 12 of 150 on Linux within 300 µs; none with the
  two a second apart).
- **Q24. A close of a download cuts the write under way.** Closing a portal from a remote pipe,
  ratd cuts the write of its answer it is in, which a client taking nothing more would hold, and
  the connection is lost with it: the client finds it failing ("tls: bad record MAC") or closed,
  without the outcome ratd tells, having received up to a write (32 KiB) more than ratd counts.
  The rat that asked tells ratd's answer to its close all the same; another rat holding the
  portal (Q21) tells a cut, the portal broken either way. A stream flowing steadily is in a write
  one close in two or three: 6 to 12 closes of 20 lost that connection, none of 20 for a command
  writing 100 B every 10 ms. A client taking nothing more (its local pipe read by no command, for
  one) holds that write, and the close is then answered after 5 seconds, not at once: Go closes
  the connection, and the close alert of TLS waits that long for such a client. ratd's pipe is
  deleted then (P9), the command writing getting its broken pipe then: 5.0 s, three closes of
  three. Both measured on 2026-12-04, on macOS and Linux.

**For the descriptions of the tools**, not promises: a command at a local pipe runs in the
background of the agent's shell, which otherwise waits on it; to stop a stream midway, stop the
command reading first, then cancel; an exchange in two directions takes two portals, one each
way.

## One direction

A portal has a direction, told when it is asked, and a pipe carries one: a named pipe is a single
queue, and a process holding it both ways reads back what it wrote itself (checked on macOS and
Linux, 2026-12-01). An exchange in two directions is two portals, one each way, with nothing
added. Rejected: a portal in two directions over a WebSocket, each side reading and writing its
pipe as its command chooses. It takes two pipes a side, or a socket, which no `cat` opens;
finding the direction from what the command does means taking both ends of a pipe at once, which
How a portal waits rejects; and a WebSocket brings a dependency and a framing of its own without
lifting Q15, a close travelling behind the data nobody read there too.

## How a portal waits

Opening one end of a pipe waits until a command opens the other: a portal sits in that open, and
needs to know nothing more. It moves what comes through; until then it waits, to be closed or
used. So no byte is ever written into a pipe nobody reads, and Done is never told of a stream
nobody took. Rejected: taking our end at once and then looking for a command at the other, which
writes into an empty pipe and no longer sees a stream end. The price: a progress answer says
that nothing came through yet, not whether a command is there.

A close takes a side out of that open by opening the other end itself for an instant, then
closing both, the name deleted first. A command arriving at that very instant finds no pipe, or
gets what a close asked gives any command (P6, Q2); on macOS it may be left in its open instead
(Q23).

## The link

One HTTP request is the portal: opened as the portal opens, alive for as long as it is, ended as
it closes. Its headers say ready, and only its body waits. A download does so already: ratd
answers its headers, then the body comes as the command writes. An upload does the same the
other way: ratd answers its headers before it reads any byte of the body, which then waits for
the command reading. The status being sent by then, how the portal ended is told after the
stream, in a trailer, as a download tells a failure today.

Measured on 2026-11-25 with Go's server and client, HTTP/1.1, without TLS: the headers of the
answer reach the client at once, 3 MiB of body sent after them arrive whole, and the trailer
tells the outcome. Two conditions: the server allows both directions at once
(`EnableFullDuplex`), and the request does not ask for a go-ahead (`Expect: 100-continue`), which
a final answer cancels, the client then sending no body at all.

For an upload this means an answer that starts before its request was sent whole. HTTP/1.1
allows it, and few programs expect it: it is the one unusual thing a portal does on the wire,
and the reason it is written here at length. Rejected: an interim answer (`100 Continue`, as the
go-ahead of a file upload today, or `102`) saying ready, the real answer coming at the end. It is
the common path, but it gives an upload and a download two different ways to say ready, where
"the headers say ready, the body waits" is one rule for both. It stays the way back if this one
meets an obstacle. Confirmed on 2026-11-25 over mutual TLS, on the real pair: ready comes back
before ratd read any byte of the body, and 8 MiB sent after it arrive whole.

## Confirmed

No design question is left open, and the two facts the design leans on were checked on the real
stack, over TLS: an upload answered before its body is sent (see The link), and a side touching a
connection whose other end is gone getting an error in a bounded time, with no timeout and no
heartbeat of ours: a portal waits to be used or closed, and a side needs to know the other is
gone only when it has something to do with it, which is when the connection tells.

Measured on 2026-11-26 on Linux 7.0 with Go 1.27, a connection set up as ratd and its clients
set theirs up, every packet between the two sides then dropped, neither a close nor a reset
reaching either, as when a machine loses power:

| What the side was doing | Told after | By |
|---|---|---|
| waiting in a read, nothing in flight: ratd reading the body of an upload, or serving a download no command writes (its request ends); rat reading a download or the answer of an upload | 150 to 170 s | the keepalive probes Go sets on every connection, listened on or dialed (150 s on ratd's side, 165 s on a client's) |
| writing, data in flight: ratd sending a download a command writes, rat sending an upload | 16 min | the system giving up retransmitting (`net.ipv4.tcp_retries2`, 15 by default) |

A side touching nothing is told nothing, which is Q15: ratd holding an upload no command reads.
rat holding an upload from a local pipe no command writes into is not one: it waits for the answer
of ratd meanwhile, the first row, and was told after 168 s (measured on 2026-12-01).
Meanwhile a command writing into a pipe waits on a full pipe, then gets a broken pipe; rat tells
a transfer that moves nothing, and a `cancel` cuts it at once. Not measured on macOS, where
dropping packets takes root: the probes are Go's there too, the retransmissions the system's.

Measured on 2026-11-25, on macOS and Linux, over TLS, for Q15: the context of a request ends
when its client leaves only if something reads its body; asked about the socket without reading
it, the system tells a client that reset the connection, and one that closed it once all it sent
was received, but not one that closed it while sending a file larger than the connection holds,
the notice of the close travelling behind that data. Rejected with it: a buffer read ahead of the
command, which sees the cut of a file smaller than itself alone; rat asking ratd to close at its
own cut, one more message between the two.

Measured so far, on macOS and Linux unless said: a pipe deleted under a command reading it
changes nothing for that command, which ends with status 0 on what it got once the other end
closes (macOS, 2026-11-24); a command started after the deletion fails with "No such file or
directory"; a pipe removed once both ends are open keeps working.
