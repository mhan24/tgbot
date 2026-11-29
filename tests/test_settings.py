import io
import sqlite3
import unittest
from contextlib import redirect_stdout
from unittest.mock import patch

from settings import configure, read_settings


class SettingsTests(unittest.TestCase):
    def setUp(self):
        self.db = sqlite3.connect(':memory:')
        self.addCleanup(self.db.close)

    def test_initial_setup_and_selective_edits(self):
        output = io.StringIO()
        with redirect_stdout(output), patch('sys.stdin.isatty', return_value=True), \
                patch('settings.getpass', side_effect=['private-token', 'private-secret']) as hidden, \
                patch('builtins.input', side_effect=['-1', '-2', '', 'https://example.org/v', 'site']):
            configure(self.db, [])
        self.assertEqual(hidden.call_count, 2)
        self.assertNotIn('private-', output.getvalue())
        self.assertEqual(read_settings(self.db)['TELEGRAM_BOT_TOKEN'], 'private-token')
        with redirect_stdout(output), patch('builtins.input', side_effect=['', 'model']):
            configure(self.db, ['GROUP_ID', 'AI_MODEL'])
        with redirect_stdout(output), patch('builtins.input', return_value='-'):
            configure(self.db, ['AI_MODEL'])
        saved = read_settings(self.db)
        self.assertEqual(saved['GROUP_ID'], '-1')
        self.assertNotIn('AI_MODEL', saved)
        self.assertNotIn('TELEGRAM_CHANNEL', saved)

    def test_cancelled_or_invalid_edits_do_not_overwrite_settings(self):
        read_settings(self.db)
        self.db.execute("INSERT INTO settings VALUES ('AI_MODEL', 'original')")
        for invalid in ['-', 'wrong id', EOFError()]:
            with self.subTest(invalid=invalid), redirect_stdout(io.StringIO()), \
                    patch('builtins.input', side_effect=['new', invalid]), self.assertRaises(SystemExit):
                configure(self.db, ['AI_MODEL', 'GROUP_ID'])
            self.assertEqual(read_settings(self.db), {'AI_MODEL': 'original'})
