import datetime
import decimal
import hmac
import ipaddress
import json
import re
import subprocess
import sys
import urllib.parse
import zoneinfo


def require(values, *keys):
    for key in keys:
        if not values.get(key, '').strip():
            raise ValueError(f'{key} is required and must not be empty')


def boolean(values, key):
    value = values.get(key, 'false').lower()
    if value not in ('true', 'false'):
        raise ValueError(f'{key} must be true or false')
    return value == 'true'


def positive(values, key, allow_zero=False):
    try:
        number = int(values.get(key, '0'))
    except ValueError:
        raise ValueError(f'{key} must be an integer')
    if number < 0 or (number == 0 and not allow_zero):
        raise ValueError(f'{key} must be ' + ('nonnegative' if allow_zero else 'positive'))
    return number


def duration(admin, name, default):
    # Match the compound and fractional units accepted by time.ParseDuration.
    units = {'h': 3600_000_000_000, 'm': 60_000_000_000, 's': 1000_000_000,
             'ms': 1000_000, 'us': 1000, 'µs': 1000, 'μs': 1000, 'ns': 1}
    remaining = admin.get(name, default).removeprefix('+')
    total = 0
    while remaining:
        part = re.match(r'([0-9]+(?:\.[0-9]*)?|\.[0-9]+)(ns|us|µs|μs|ms|s|m|h)', remaining)
        if not part:
            raise ValueError(f'Invalid {name}')
        total += int(decimal.Decimal(part[1]) * units[part[2]])
        remaining = remaining[part.end():]
    if not units['m'] <= total <= 24 * units['h']:
        raise ValueError(f'{name} must be between 1m and 24h')
    return total


def validate_admin(admin, app, database_url):
    require(admin, 'ADMIN_SMS_KEY', 'ADMIN_PROXY_IP', 'ADMIN_PREFIX', 'ADMIN_TOTP_KEY',
            'ADMIN_AUTH_KEY', 'ADMIN_SMS_SENDER', 'DATABASE_URL', 'CURSOR_SECRET')
    if not re.fullmatch('[a-f0-9]{32,64}', admin['ADMIN_PREFIX']):
        raise ValueError('ADMIN_PREFIX must be 32 to 64 lowercase hex characters')
    try:
        proxy = ipaddress.ip_address(admin['ADMIN_PROXY_IP'])
    except ValueError:
        raise ValueError('Invalid ADMIN_PROXY_IP') from None
    if ('%' in admin['ADMIN_PROXY_IP'] or proxy.is_multicast or proxy.is_unspecified or
            proxy.is_link_local or proxy.is_loopback or getattr(proxy, 'ipv4_mapped', None) or
            str(proxy) == '255.255.255.255'):
        raise ValueError('Invalid ADMIN_PROXY_IP')
    if not re.fullmatch('98[0-9]{3,18}', admin['ADMIN_SMS_SENDER']):
        raise ValueError('ADMIN_SMS_SENDER must be a 98-format sender')
    if not re.fullmatch('[!-~]+', admin['ADMIN_SMS_KEY']) or admin['ADMIN_SMS_KEY'] == app.get('CANDOO_API_KEY'):
        raise ValueError('Dedicated admin SMS credentials required')
    if admin.get('CANDOO_API_KEY') or any(boolean(admin, k) for k in (
            'ALLOW_INSECURE_PROVIDER_HTTP', 'CANDOO_SEND_ENABLED', 'CANDOO_STATUS_ENABLED', 'CANDOO_INBOUND_ENABLED')):
        raise ValueError('Console must not enable gateway workers, global credentials or insecure HTTP')
    url = urllib.parse.urlparse(admin.get('CANDOO_BASE_URL', 'https://api.candoosms.com'))
    if url.scheme != 'https' or not url.hostname or url.username is not None or url.query or url.fragment or url.path not in ('', '/'):
        raise ValueError('Console CANDOO_BASE_URL must be a bare HTTPS origin')
    if admin.get('ADMIN_WRITES', 'false') not in ('true', 'false'):
        raise ValueError('ADMIN_WRITES must be true or false')
    if duration(admin, 'ADMIN_IDLE', '15m') > duration(admin, 'ADMIN_LIFETIME', '8h'):
        raise ValueError('ADMIN_IDLE exceeds ADMIN_LIFETIME')
    for key in ['PROVIDER_MASTER_KEY', 'API_KEY_PEPPER']:
        if admin.get(key, '').lower() != app[key].lower():
            raise ValueError(f'Console {key} mismatch')
    for key in ['ADMIN_AUTH_KEY', 'ADMIN_TOTP_KEY', 'CURSOR_SECRET']:
        pattern = r'(?:[a-fA-F0-9]{2}){32,}' if key == 'CURSOR_SECRET' else r'[a-fA-F0-9]{64}'
        if not re.fullmatch(pattern, admin[key]):
            raise ValueError(f'Invalid console {key}')
    keys = [admin[k].lower() for k in ['PROVIDER_MASTER_KEY', 'API_KEY_PEPPER', 'CURSOR_SECRET',
                                      'ADMIN_TOTP_KEY', 'ADMIN_AUTH_KEY']]
    if len(set(keys)) != len(keys):
        raise ValueError('Console keys must be independent')
    panel_db = urllib.parse.urlparse(admin['DATABASE_URL'])
    if (panel_db.scheme not in ('postgres', 'postgresql') or not panel_db.password or
            (panel_db.hostname, panel_db.port, panel_db.path, panel_db.username) !=
            ('db', 5432, database_url.path, 'jazebeh_console')):
        raise ValueError('Console must use the restricted role on the gateway database')


def verify_pin(admin):
    # Read only the verifier. Older databases are checked by the candidate binary.
    query = r"""SELECT to_regclass('administration.totp_key_check') IS NOT NULL AS migrated \gset
\if :migrated
SELECT coalesce((SELECT encode(verifier,'hex') FROM administration.totp_key_check), 'legacy');
\else
SELECT 'legacy';
\endif
"""
    cmd = sys.argv[2:] + ['exec', '-T', 'db', 'sh', '-c',
        'PGPASSWORD="$POSTGRES_PASSWORD" psql -X -qAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"']
    result = subprocess.run(cmd, input=query, capture_output=True, text=True, check=True).stdout.strip()
    if result == 'legacy':
        print('Legacy TOTP seeds will be checked by the candidate image before shutdown.', file=sys.stderr)
        return
    expected = hmac.digest(bytes.fromhex(admin['ADMIN_TOTP_KEY']), b'jazebeh/admin-totp/v1', 'sha256').hex()
    if not hmac.compare_digest(result, expected):
        raise ValueError('Console TOTP verifier missing or ADMIN_TOTP_KEY mismatch')


try:
    # Validate Compose's resolved values, including interpolation, without printing them.
    raw = subprocess.run(sys.argv[2:] + ['config', '--format', 'json'], capture_output=True, check=True)
    services = json.loads(raw.stdout)['services']
    app = services['app']['environment']
    db = services['db']['environment']
    require(app, 'APP_PORT', 'DATABASE_URL', 'API_KEY_PEPPER', 'CURSOR_SECRET',
            'CANDOO_BASE_URL', 'CANDOO_TIMEZONE',
            'CANDOO_CORRELATION_START', 'MAX_PENDING_JOBS', 'MAX_DATABASE_BYTES')
    require(db, 'POSTGRES_DB', 'POSTGRES_USER', 'POSTGRES_PASSWORD', 'APP_DB_PASSWORD')
    if db['POSTGRES_USER'] == 'jazebeh_app':
        raise ValueError('POSTGRES_USER must be a separate bootstrap administrator')
    if app['APP_PORT'] != '8080':
        raise ValueError('APP_PORT must be 8080 to match the loopback Compose mapping')
    for key in ('API_KEY_PEPPER', 'CURSOR_SECRET'):
        value = app[key]
        if len(value) < 64 or len(value) % 2 or not re.fullmatch(r'[0-9a-fA-F]+', value):
            raise ValueError(f'{key} must be hex encoding of at least 32 bytes')
    master = app.get('PROVIDER_MASTER_KEY', '')
    if not re.fullmatch(r'[0-9a-fA-F]{64}', master) or master.lower() in (app['API_KEY_PEPPER'].lower(), app['CURSOR_SECRET'].lower()):
        raise ValueError('PROVIDER_MASTER_KEY must be an independent 32-byte hex secret')
    if any(marker in app.get('CANDOO_API_KEY', '').upper() for marker in ('YOUR_', 'PASTE', 'CHANGE_ME')):
        raise ValueError('CANDOO_API_KEY still contains a placeholder')
    url = urllib.parse.urlparse(app['CANDOO_BASE_URL'])
    if url.scheme != 'https' or not url.hostname or url.username or url.query or url.fragment or url.path not in ('', '/'):
        raise ValueError('CANDOO_BASE_URL must be a bare HTTPS origin')
    if boolean(app, 'ALLOW_INSECURE_PROVIDER_HTTP'):
        raise ValueError('ALLOW_INSECURE_PROVIDER_HTTP must be false in production')
    for key in ('API_KEY_PEPPER', 'CURSOR_SECRET'):
        if app[key] == app.get('CANDOO_API_KEY', ''):
            raise ValueError('Provider and application secrets must be different')
    for cidr in app.get('TRUSTED_PROXY_CIDRS', '').split(','):
        if cidr.strip():
            ipaddress.ip_network(cidr.strip(), strict=False)
    zoneinfo.ZoneInfo(app['CANDOO_TIMEZONE'])
    positive(app, 'CANDOO_CORRELATION_START', allow_zero=True)
    positive(app, 'MAX_PENDING_JOBS')
    positive(app, 'MAX_DATABASE_BYTES')
    send = boolean(app, 'CANDOO_SEND_ENABLED')
    status = boolean(app, 'CANDOO_STATUS_ENABLED')
    inbound = boolean(app, 'CANDOO_INBOUND_ENABLED')
    if inbound:
        require(app, 'CANDOO_API_KEY')
    if send and not status:
        raise ValueError('CANDOO_STATUS_ENABLED=true is required when sending is enabled')
    if send:
        positive(app, 'CANDOO_MESSAGES_PER_SECOND')
        positive(app, 'CANDOO_REQUESTS_PER_SECOND')
    if status:
        positive(app, 'CANDOO_STATUS_REQUESTS_PER_SECOND')
    if inbound:
        positive(app, 'CANDOO_INBOUND_REQUESTS_PER_SECOND')
        require(app, 'INBOUND_START_AT')
        datetime.datetime.fromisoformat(app['INBOUND_START_AT'].replace('Z', '+00:00'))
    database_url = urllib.parse.urlparse(app['DATABASE_URL'])
    if database_url.scheme not in ('postgres', 'postgresql') or database_url.hostname != 'db':
        raise ValueError('DATABASE_URL must use the Compose db hostname')
    if database_url.port != 5432:
        raise ValueError('DATABASE_URL must use db:5432')
    if database_url.username != 'jazebeh_app':
        raise ValueError('DATABASE_URL must use the jazebeh_app role')
    if urllib.parse.unquote(database_url.password or '') != db['APP_DB_PASSWORD']:
        raise ValueError('DATABASE_URL password does not match APP_DB_PASSWORD')
    if database_url.path.lstrip('/') != db['POSTGRES_DB']:
        raise ValueError('DATABASE_URL database does not match POSTGRES_DB')
    if sys.argv[1]:
        admin = services['console']['environment']
        validate_admin(admin, app, database_url)
        verify_pin(admin)
    print('true' if send else 'false', 'true' if status else 'false', 'true' if inbound else 'false', app['APP_PORT'], 'true' if app.get('CANDOO_API_KEY') else 'false')
except (subprocess.CalledProcessError, json.JSONDecodeError, TypeError, AttributeError):
    sys.exit('Unable to verify resolved Compose configuration or console database')
except (ValueError, KeyError, zoneinfo.ZoneInfoNotFoundError) as error:
    sys.exit(f'Environment validation failed: {error}')
