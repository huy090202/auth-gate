# Guards for scripts that delete or rewrite data. Sourced by the setup-and-deploy, console and
# portal libs, after they set STAGE and define die. Defines only these two functions.
# shellcheck shell=bash

# refuse_prod NAME: stop a script that must never touch prod.
refuse_prod() {
  [ "$STAGE" != prod ] || die "$1 refuses stage prod"
}

# purge_confirm STACK PROD_FLAG [WHAT]: the typed confirmation of a purge script. PROD_FLAG is 1
# when the caller passed --prod. Prod needs the flag and the words "purge prod"; any other stage
# refuses the flag and asks for the stack name. WHAT completes the prompt ("to delete WHAT").
purge_confirm() {
  local stack="$1" prod_flag="$2" what="${3:-the stack}" want answer
  if [ "$prod_flag" = 1 ] && [ "$STAGE" != prod ]; then
    die "--prod is for STAGE=prod only (STAGE=$STAGE)"
  fi
  if [ "$STAGE" = prod ] && [ "$prod_flag" != 1 ]; then
    die "STAGE=prod needs --prod"
  fi
  want="$stack"
  [ "$STAGE" != prod ] || want="purge prod"
  read -r -p "Type '$want' to delete $what: " answer || answer=""
  [ "$answer" = "$want" ] || die "confirmation did not match; nothing deleted"
}
