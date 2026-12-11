"""Report wall time and peak process RSS for a Linux CI command."""

import resource
import subprocess
import sys
import time

label, *command = sys.argv[1:]
started = time.monotonic()
result = subprocess.run(command)
peak = resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss
print(f"{label} elapsed_s={time.monotonic() - started:.2f} max_process_rss_kib={peak}", file=sys.stderr)
sys.exit(result.returncode if result.returncode >= 0 else 128 - result.returncode)
