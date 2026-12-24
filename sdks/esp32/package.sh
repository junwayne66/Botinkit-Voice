#!/bin/sh
# Produce a board-neutral ESP-IDF library. Never use a serial port.
set -eu
cd "$(dirname "$0")"
exec "${PYTHON:-python3}" -B portable/package.py
