import sys
sys.path.insert(0, 'update/_work')
from patchlib import replace_once

replace_once(
    'app/config_server_discovery.go',
    'const configServerOAuthDiscoveryTimeout = 5 * time.Second\n',
    '// configServerOAuthDiscoveryTimeout mirrors Rust DISCOVERY_TIMEOUT. It is a\n'
    '// variable so tests can shorten the window instead of waiting it out.\n'
    'var configServerOAuthDiscoveryTimeout = 5 * time.Second\n',
)
print("patched")
