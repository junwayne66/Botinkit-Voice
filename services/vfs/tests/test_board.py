import json
import unittest
from app.board import BoardCall


def chunk(part,name='',index=0):
    return dict(index=index, function=dict(name=name, arguments=part))


class Display(unittest.TestCase):
    def test_complete_tool_only(self):
        call=BoardCall()
        self.assertIsNone(call.result('stop'))
        call.add(chunk('{"speech":"短句。","markdown":"## 清', 'display_board'))
        call.add(chunk('单"}'))
        self.assertEqual(call.result('tool_calls'),('短句。','## 清单'))

    def test_invalid_or_unfinished_never_displays(self):
        args=json.dumps(dict(speech='短句',markdown='文本'))
        for parts,reason in [
            ([chunk(args,'other')],'tool_calls'),
            ([chunk(args,'display_board')],'length'),
            ([chunk(args,'display_board',1)],'tool_calls'),
            ([chunk(args,'display_board'),chunk(args,'display_board')],'tool_calls'),
            ([chunk('{"markdown":"x"}','display_board')],'tool_calls'),
            ([chunk('{"speech":"ok","markdown":4}','display_board')],'tool_calls'),
            ([chunk('{','display_board')],'tool_calls'),
        ]:
            with self.subTest(reason=reason),self.assertRaises(ValueError):
                call=BoardCall()
                for part in parts:call.add(part)
                call.result(reason)
