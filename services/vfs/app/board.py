"""A display-only model output. It cannot run commands or invoke external services."""
import json

TOOL = {
    'type': 'function',
    'function': {
        'name': 'display_board',
        'description': '在用户的聊天板上展示便于阅读的解释、表格或步骤。普通口头回答不要调用。',
        'parameters': {
            'type': 'object',
            'properties': {
                'speech': {'type': 'string', 'description': '只读这一句简短的中文口语，不念表格和标记'},
                'markdown': {'type': 'string', 'description': '供用户看的简明 Markdown，最多两百字，禁止 HTML 和图片'},
            },
            'required': ['speech', 'markdown'],
            'additionalProperties': False,
        },
    },
}


class BoardCall:
    def __init__(self):
        self.name = ''
        self.args = ''

    def add(self, delta):
        fn = delta['function']
        if delta.get('index') != 0 or delta.get('type','function') != 'function':
            raise ValueError('unexpected_call')
        self.name += fn.get('name') or ''
        self.args += fn.get('arguments') or ''
        if len(self.args)>16384 or not 'display_board'.startswith(self.name):
            raise ValueError('invalid_display')

    def result(self, finish):
        if not self.name and not self.args and finish=='stop':
            return None
        if self.name!='display_board' or finish!='tool_calls':
            raise ValueError('incomplete_display')
        body=json.loads(self.args)
        if not isinstance(body,dict) or set(body)!={'speech','markdown'}:
            raise ValueError('invalid_fields')
        for key,limit in [('speech',120),('markdown',4096)]:
            text=body[key]
            if not isinstance(text,str) or not text.strip() or len(text)>limit:
                raise ValueError('invalid_display')
            text.encode('utf-8')
        return body['speech'].strip(),body['markdown'].strip()
