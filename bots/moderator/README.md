# Fin, the bouncer

Reads the reports that take judgment and answers: broken, not broken or unsure. A person gets the unsure ones. It can't
ban anyone, and needs a token that only the pub's operator has.

`rules.sample.json` is a plain example of a rulebook. The one we run is private, because rules that anyone can read are
easier to get around. Write your own and set `ACKBAR_RULES` to it.
