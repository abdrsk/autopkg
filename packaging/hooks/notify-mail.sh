#!/bin/sh
# EXAMPLE notify command: mail every event to root (needs a working `mail`).
#   [notify]
#   command = "/usr/local/lib/autopkg/hooks/notify-mail.sh"
#   on = ["failure", "reboot", "pending"]
# autopkg passes AUTOPKG_EVENT, AUTOPKG_MESSAGE and AUTOPKG_HOST in the environment.
printf '%s\n' "$AUTOPKG_MESSAGE" | mail -s "autopkg on $AUTOPKG_HOST: $AUTOPKG_EVENT" root
