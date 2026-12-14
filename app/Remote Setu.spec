# -*- mode: python ; coding: utf-8 -*-
import os
import re

# One version for the bundle: the same string the app reports.
with open(os.path.join(SPECPATH, 'rdp_manager', '__init__.py'), encoding='utf-8') as _f:
    APP_VERSION = re.search(r'__version__\s*=\s*"([^"]+)"', _f.read()).group(1)


a = Analysis(
    ['ubuntu_rdp_manager.py'],
    pathex=[],
    binaries=[],
    datas=[('receiver', 'receiver'), ('assets/rdp-link-tcc', 'assets')],
    hiddenimports=['office_viewer'],
    hookspath=[],
    hooksconfig={},
    runtime_hooks=[],
    excludes=['pytest', 'unittest', 'pydoc_data', 'test', 'numpy'],
    noarchive=False,
    optimize=0,
)
pyz = PYZ(a.pure)

exe = EXE(
    pyz,
    a.scripts,
    [],
    exclude_binaries=True,
    name='Remote Setu',
    debug=False,
    bootloader_ignore_signals=False,
    strip=False,
    upx=True,
    console=False,
    disable_windowed_traceback=False,
    argv_emulation=False,
    target_arch=None,
    codesign_identity=None,
    entitlements_file=None,
    icon=['assets/icon.icns'],
)
coll = COLLECT(
    exe,
    a.binaries,
    a.datas,
    strip=False,
    upx=True,
    upx_exclude=[],
    name='Remote Setu',
)
app = BUNDLE(
    coll,
    name='Remote Setu.app',
    icon='assets/icon.icns',
    bundle_identifier='io.github.mahajantarun.rdplink',
    version=APP_VERSION,
    info_plist={
        'CFBundleDisplayName': 'Remote Setu',
        'CFBundleShortVersionString': APP_VERSION,
        'CFBundleVersion': APP_VERSION,
        'LSMinimumSystemVersion': '12.0',
        'LSApplicationCategoryType': 'public.app-category.utilities',
        'NSHighResolutionCapable': True,
        'NSHumanReadableCopyright': 'Copyright (c) Tarun Mahajan. MIT License.',
        # macOS refuses (or kills) access to these without a usage string.
        'NSCameraUsageDescription':
            'Remote Setu sends this camera to the remote computer when you turn on camera sharing.',
        'NSMicrophoneUsageDescription':
            'Remote Setu sends this microphone to the remote computer when you turn on microphone sharing.',
        'NSLocalNetworkUsageDescription':
            'Remote Setu finds and connects to computers on your local network.',
        'NSBonjourServices': ['_office-rdp._tcp'],
        'NSAppleEventsUsageDescription':
            'Remote Setu opens Terminal and System Settings to finish setup steps you start.',
    },
)
