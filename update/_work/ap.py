import subprocess, sys
exe = r'C:\Users\huoga\.gcode\packages\app-server-daemon\current\bin\codex.exe'
patch = open(sys.argv[1], encoding='utf-8').read().rstrip('\n')
r = subprocess.run([exe, '--codex-run-as-apply-patch', patch], capture_output=True, text=True)
print(r.stdout, end='')
print(r.stderr, end='')
sys.exit(r.returncode)
