#!/bin/bash
# A simple script to test variables and function calls in the debugger.

echo "Start of script"
x=10
y=20
z=$((x + y))

func_one() {
    local a=100
    local b=200
    echo "Inside func_one: a=$a, b=$b"
    func_two
}

func_two() {
    local c=300
    echo "Inside func_two: c=$c"
}

func_one
echo "End of script, z=$z"
