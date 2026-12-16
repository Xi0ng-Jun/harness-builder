import json
import os
from pathlib import Path
from score import grade

label = Path(os.environ['HB_CASE_DIR']) / 'answer.json'
submission = Path(os.environ['HB_SUBMISSION_DIR']) / 'result.json'
print(json.dumps({'score': grade(label, submission)}))
