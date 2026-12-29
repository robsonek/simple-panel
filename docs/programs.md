# Programs that run all the time

A site with PHP can have programs that run all the time, for example a worker that does the jobs of a queue. The server starts them, starts them again when they end, and gives them the new code after a deployment. A command that only has to run now and then is a [cron job](cron.md).

A program runs as the user of the site and can do what a cron job of the site can do. It cannot choose a port to listen on, so it cannot be a web server of its own. If it offers something to the PHP of the site, let it listen at a socket that is a file in the directory of the site.

## Adding a program

1. Open the site and go to **Programs**.
2. Unfold **Add a program**. For Laravel, choose **Fill the form for Horizon** or **Fill the form for a queue worker**. For anything else, enter a name and the command.
3. Choose **Continue**, and confirm it with a code.
4. Go back to the tab. After a moment, the program is "Running". **Show** leads to its page, which has what it writes, and its settings.

The button only fills the form. You look at the program, change it if you like, and confirm it like any other.

The command is one line, which `bash` runs in the directory of the site. `php` is the version of the site. The command has to go on by itself: a program that puts itself into the background looks as if it had ended. Do not write passwords into it, because all administrators see it, and it is kept in the logs of the panel.

A site can have 10 programs. They share its memory with PHP, the cron jobs and [Redis](redis.md).

## New code

A program reads its code once, when it starts. After you have changed the code, it has to start again:

- **After a deployment,** `simple-panel site reload` runs at the end, which restarts the programs of the site as well, see [Deployments](deployment.md#why-the-reload-comes-last).
- **By hand,** run `simple-panel site reload` in an SSH session, or `simple-panel program restart` with the name for one alone, or choose **Restart** on the page of the program. If it is at work, the panel asks first, and says how long it has for that.

An update of PHP and another PHP version for the site restart the programs too.

An update of the panel leaves running programs alone. If it changes the sandbox, the new restrictions apply when a program next starts. To have them at once, choose **Restart** on the page of the program: it finishes its present job first.

### A program that deployments leave alone

This is for a program that has nothing to do with the code of your project, such as one that keeps a connection to a messenger open. Take out the tick at **Restart it for new code**, in the form for a new program or in the **Settings** on the page of one that is there. Then neither `simple-panel site reload` nor an update of PHP or another version of it restarts the program. You need no code for that, and the program goes on meanwhile.

It then uses what it has loaded until somebody restarts it, also if an update of PHP or of the server has closed a security hole in that. So restart it now and then, on its page or with `simple-panel program restart`. It also starts again with the server, after a crash, and with another command. For Horizon and a queue worker, leave the tick where it is, or they do their work with old code.

## Pausing a program from the site

This is for deployments and scripts of your project that must not have a program at work meanwhile, for example while they change the tables that it uses. The user of the site can do that himself, in an SSH session, a cron job, PHP or another program:

```sh
simple-panel program list
simple-panel program stop queue
simple-panel program start queue
simple-panel program restart queue
```

- **`list`** shows the programs of the site and how they are.
- **`stop`** has the program finish what it is doing, waits for that, and ends once the program has ended.
- **`start`** starts it again, with the files that are there then. In a script that does not know whether the program is paused, write `simple-panel program start --if-paused queue`: if it is not paused, is switched off or does not exist, this does nothing and is no error.
- **`restart`** is both, for one program alone. It also works for one that deployments leave alone.

[A deployment that has to stop the queue](deployment.md#a-deployment-that-has-to-stop-the-queue) is a complete example. As the administrator, you put `sudo` in front of it and the domain before the name, for example `sudo simple-panel program stop example.com queue`.

What you should know about that:

- **There is no time limit for the work.** `stop` and `restart` wait for as long as it takes, and say so. If you end that with Ctrl-C, the program finishes its work all the same. After `stop` it then stands still, and after `restart` it starts again. Only if you end `restart` within the first two seconds, it may not have begun, and then nothing happens.
- **A pause lasts until somebody ends it,** also over `simple-panel site reload`, another command, a restart of the server and an update of the panel. So a script that begins one has to end it, also if something fails in between.
- **The panel shows it:** the program is "Paused", with a warning on the dashboard and on the overview of the site. **Restart** on its page ends the pause and starts the program. That needs a code, because a deployment may still be at work.
- **What you switch on in the panel is not paused,** even if it was before you have switched it off.

If one of these commands says that a program was started before the panel was updated, run `simple-panel site reload` once. That is so for programs that have run since a version before 0.4.

## Finishing the work

A restart cuts no job off at once. The program is asked to end, may finish what it is doing, and then starts again with the new files. Meanwhile, the panel says "Finishing its work", and until when at the latest. Nothing waits for it: a deployment ends at once, and several of them in a row lead to one start with the newest code.

How long that may take is **Time to finish its work (minutes)**, which is 10 unless you change it, and 180 at most. Enter more than your longest job needs. What is not done by then is cut off. A program that is finishing its work already keeps the time that it has: another one that you save meanwhile counts only from the next time on. So do that before you deploy or restart.

What happens decides how much time there is:

| What happens | Time for the present work |
|---|---|
| **Restart**, `simple-panel site reload`, another command, switched off | the time of the program |
| The server restarts | at most 10 minutes |
| The program is deleted, or the site is disabled, restored or deleted | 30 seconds |
| `simple-panel program stop` or `restart` | no limit, until one of the others comes in between |

So if you want to delete a program that is at work, switch it off first, and delete it once it is "Off".

The database can still go away under a job: an update of MariaDB restarts it, which takes some seconds. A job has to cope with that, for example by being tried again.

### Which commands can do that

The program has to end properly when it gets the signal `SIGTERM`. `queue:work` and Horizon do. One that does nothing with the signal is ended at once, in the middle of its work.

How the command starts the program does not matter. After `cd current &&`, with more commands behind it, in a loop, in a pipe or with `flock`, the signal still goes to the program and not to the shell around it. What would come after it in the command is not run then. Only a command with a `trap` for `TERM` of its own has to pass the signal on to the program itself, or the program works on until its time is over, and is then cut off.

If your program is a `bash` script with such a `trap`, leave the `trap` out and start the real program in its last line with `exec`, or have the script run by `sh` instead of `bash`, if it needs nothing that only `bash` has. `bash` itself can lose the signal if it comes right before a `$(...)`, and then the script works on until its time is over.

## What the states mean

If several things are true, the worst comes first, and how the program runs stands beside it, for example "Other settings, Running".

- **"Running":** all is well. The line below it says if it has ended by itself or with an error since the server has started, or since somebody has restarted or changed it in the panel.
- **"Started again":** it has ended by itself a moment ago, and runs again. See "Starts again in a moment".
- **"Runs again after an error" or "Ended with errors":** it has ended with an error within the last hour, or with some that can be as young: the server only knows when the last end was, also if that was one without an error. If the number grows, look at what the program has written: **Show** leads to it.
- **"Finishing its work":** see above.
- **"Starts again in a moment":** it has ended. One that ends itself now and then, such as `queue:work --max-time=3600`, is there for a second. If it ends right after each start, the pauses grow to a minute: then it has nothing to do, or is no program that runs all the time.
- **"Broken":** it ends with an error right after each start, at least three times in a row, or the server cannot start it at all. The overview of the site and the dashboard say so as well. The server goes on trying once a minute, so it comes back by itself once the reason is gone.
- **"Paused":** the site has stopped it with `simple-panel program stop`, see [Pausing a program from the site](#pausing-a-program-from-the-site). If no deployment is at work, somebody has forgotten to start it again, and nothing does its work. **Restart** ends that.
- **"Not known right now":** it is there, but the panel cannot tell whether it works or is paused, because what the site has written about that cannot be read. That is usually over after a moment. If it stays, choose **Restart**.
- **"Off":** you have switched it off, or the site is disabled.
- **"Does not run":** somebody has stopped it on the server. **Restart** brings it back.
- **"Stopped for a restore":** the site is being [restored](backups.md#restoring-a-site), or that was cut off. It starts again by itself once that has ended or was undone.
- **"Not deleted":** you have deleted it, but that has not worked, and it may go on running. Delete it again.
- **"Being changed", "Being deleted" or "Not known":** a job is still at it, or the site was put back and its settings are not there yet.
- **"Other settings", "Change not finished" or "Not on the server":** see [If the panel and the server differ](#if-the-panel-and-the-server-differ).

## The output

**Output** on the page of the program shows the end of what it has written, and is loaded again every 5 seconds. The server keeps the last 10 to 20 MB in the file that the page names. You can read it over [SFTP](ssh.md), also the part before that, which ends with `.1`. It is not in the backups.

## Changing and deleting

- **For another command,** you need a code, and so for whatever else you do here that starts a command that does not run now. The present one finishes its work first. **Restart** of a program that runs only asks whether you mean it, and one that is broken, about to start or finishing its work already is restarted at once.
- **For another time to finish its work,** you need none, and the program is not restarted. If it is finishing its work at that moment, the new time counts only from the next time on.
- **For another tick at Restart it for new code,** you need none either, and the program goes on.
- **Without the tick at Runs,** the program finishes its work and stays off.
- **Delete** stops the program and deletes it with its log. That needs a code as well.

There is one exception. Whatever applies the settings of the whole site, such as **Apply the settings again** on its overview or a change on its tab **PHP**, asks for no code because of its programs. But it also starts a program that somebody has stopped on the server, and finishes a change of one that was cut off. The command is always one that was confirmed before.

The name cannot be changed. Add the program with another name, and delete the one from before.

## If the panel and the server differ

A change can fail, and somebody can restore an older backup on the server. Then the tab says how the programs there are different, and their settings do not change by themselves. What runs is what the server has. **Apply all programs again** gives the server what the panel lists, and a question before that says what it changes and which commands start. Whatever you save on the page of one program is only about that one. But a deletion that has failed is tried again with every change.

A change or a deletion that the server had begun and that was cut off, for example by a power failure, is another matter: the server finishes it by itself, at its next start or within six hours.

Programs under **Only on the server** go on running, but the panel does not know them, for example because it was installed again. The page of each one has the button **Take over**, and can delete it.

## Backups

The programs are in the [backups](backups.md) of the site with their commands. After a restore of a site that was deleted, they run again. A site with programs cannot become one without PHP before you have deleted them.

## On the server

Each program is a service of systemd with the name `sp-program-USER-NAME.service`, where `USER` is the user of the site. It does not need the panel: it goes on if the panel is stopped, updated or removed. To look at it as the administrator:

```sh
systemctl list-units 'sp-program-*'
```

If you restart one there yourself, use this option. Without it, an update of MariaDB has to wait until the program has finished its work:

```sh
sudo systemctl restart --no-block --job-mode=ignore-dependencies sp-program-USER-NAME.service
```

## If something does not work

- **"Broken", and "exit code 127":** the command was not found. Look at how it is written.
- **"Broken", and the output names a file that is not there:** the command runs in the directory of the site, and not in the one of the project. With Laravel, `artisan` is in `current`.
- **"Broken", and the server cannot start it:** the site has used up its processes, or its memory. It runs again once there is room.
- **"by SIGKILL":** it took too much memory. All programs, PHP, the cron jobs and Redis of the site share it.
- **It still does what the old code did:** it has not started again yet. Its page says since when it runs. Run `simple-panel site reload`. If that does not name it, the tick at **Restart it for new code** is missing on its page.
- **It does nothing, and the panel shows no error:** the site may have paused it. Its page says so, and `simple-panel program list` in an SSH session as well.
- **A job is done twice, or is cut off after a minute:** that is a setting of the project, see [Jobs that take long](laravel.md#jobs-that-take-long).
- **A program and a cron job do the same work:** the tab says so if both work on the queue of Laravel. Once the program runs, [disable the cron job, and delete it when it has finished](laravel.md#if-a-cron-job-does-the-queue-so-far).
