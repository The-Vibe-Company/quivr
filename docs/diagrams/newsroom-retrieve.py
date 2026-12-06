"""Search by modality.

Claim · Search by modality.
Hero · Rank matches within the requested modality.
Device · Arrows from the input through the plugin to the output.
Voice · A hand-lettered claim with the plugin ID under the action.
Format and plan · Square stack.
Depths · Read the claim, follow the arrows, then identify the plugin.
Colour · Lavender marks the plugin. Violet follows the path.
"""

from lib.plugin_position import draw


if __name__ == "__main__":
    draw(
        __file__,
        title='Search by\nmodality',
        mark='modality',
        before=('Indexed archive', None),
        stage='Rank matching records',
        plugin='newsroom.retrieve',
        after=('Search results', None),
        alt='Newsroom search ranks matching records from an indexed archive for the requested modality.',
    )
